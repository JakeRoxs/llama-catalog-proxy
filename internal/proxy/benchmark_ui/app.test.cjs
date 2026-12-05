"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

function createUI(publicReadOnly = false, fragmentHash = undefined) {
  const requests = [];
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
    replaceChildren() { this.children = []; }
    addEventListener(type, fn) { this.listeners.push({ type, fn }); }
  }
  const elements = new Map();
  const document = {
    documentElement: { dataset: { publicReadOnly: publicReadOnly ? "true" : "false" } },
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, new Element("div"));
      return elements.get(id);
    },
    createElement(tag) { return new Element(tag); },
  };
  const windowStub = { isSecureContext: true };
  if (fragmentHash !== undefined) windowStub.location = { hash: fragmentHash };
  const context = vm.createContext({
    document,
    window: windowStub,
    fetch: async (url, options) => {
      requests.push({ url, options });
      if (url.endsWith("/jobs/current")) {
        return { ok: false, status: 404, json: async () => ({}) };
      }
      return { ok: true, json: async () => url.endsWith("/runs") ? { runs: [], truncated: false } : ({}) };
    },
  });
  const source = readFileSync(join(__dirname, "app.js"), "utf8");
  const ready = vm.runInContext(`(async function () {
    globalThis.api = api;
    globalThis.displayRun = displayRun;
    globalThis.displayComparison = displayComparison;
    ${source}
  })()`, context, { filename: join(__dirname, "app.js") });
  return { context, content: document.getElementById("evidence-content"), requests, ready };
}

function text(node) {
  return [node.textContent, ...node.children.flatMap(text)];
}

test("public read-only mode lists saved summaries without a benchmark token or write controls", async () => {
  const { context, requests, ready } = createUI(true);
  await ready;
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, "/benchmark/v1/runs");
  assert.equal(requests[0].options.method || "GET", "GET");
  assert.equal(requests[0].options.headers.Authorization, undefined);
  assert.equal(requests[0].options.credentials, "same-origin");
  assert.equal(context.document.getElementById("workspace").hidden, false);
  assert.equal(context.document.getElementById("workspace").classList.contains("read-only"), true);
  assert.equal(context.document.getElementById("run-panel").hidden, true);
  assert.equal(context.document.getElementById("job-panel").hidden, true);
  assert.equal(context.document.getElementById("compare").hidden, true);
  assert.equal(context.document.getElementById("read-only-note").hidden, false);
});

test("API requests include same-origin authentication cookies", async () => {
  const { context, requests } = createUI();
  context.token = "fixture-token";
  await vm.runInContext("api('/runs')", context);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, "/benchmark/v1/runs");
  assert.equal(requests[0].options.credentials, "same-origin");
  assert.equal(requests[0].options.redirect, "error");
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

test("benchmark fragment prefills the model field without extra requests or consent", async () => {
  const { context, requests, ready } = createUI(false, "#model=repo%2Fmodel-a");
  await ready;
  assert.equal(context.document.getElementById("model").value, "repo/model-a");
  assert.ok(!context.document.getElementById("consent").checked);
  assert.equal(requests.length, 0);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.match(context.document.getElementById("message").textContent, /not readiness or effective activation/);
});

test("benchmark fragment ignores unknown keys and rejects malformed or duplicate model keys", async () => {
  for (const hash of ["#backend=local", "#model=", "#model=a&model=b", "#model=%E0%A4%A", "#model=" + "x".repeat(257), ""]) {
    const { context, requests, ready } = createUI(false, hash);
    await ready;
    assert.ok(!context.document.getElementById("model").value, `expected no prefill for ${hash}`);
    assert.equal(requests.length, 0);
    assert.equal(context.document.getElementById("message").textContent, "");
  }
});

test("benchmark fragment accepts a plain unencoded model ID and ignores sibling keys", async () => {
  const { context, requests, ready } = createUI(false, "#model=simple-id&other=1");
  await ready;
  assert.equal(context.document.getElementById("model").value, "simple-id");
  assert.equal(requests.length, 0);
});

test("mode selector is explicit and defaulted to standard", () => {
  const html = readFileSync(join(__dirname, "index.html"), "utf8");
  assert.match(html, /<select id="workload-mode">/);
  assert.match(html, /<option value="standard" selected>Standard<\/option>/);
  assert.match(html, /<option value="retrieval">Retrieval<\/option>/);
  assert.match(html, /<div id="retrieval-controls"[^>]*hidden/);
  assert.match(html, /id="prompt-target-tokens" type="number" min="256" max="32768"/);
  assert.match(html, /id="needle-position" type="number" min="0" max="1"/);
  assert.match(html, /id="seed" type="number" min="0" max="999999999"/);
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
  document.getElementById("backend").value = "local";
  document.getElementById("model").value = "fake";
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
  const jobRequest = requests.find((r) => r.url === "/benchmark/v1/jobs");
  assert.ok(jobRequest, "job request sent");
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
  document.getElementById("backend").value = "local";
  document.getElementById("model").value = "fake";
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
  const jobRequest = requests.find((r) => r.url === "/benchmark/v1/jobs");
  assert.ok(jobRequest, "job request sent");
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "retrieval");
  assert.equal(body.prompt_target_tokens, 8192);
  assert.equal(body.needle_position, 0.75);
  assert.equal(body.corpus_style, "technical");
  assert.equal(body.seed, 42);
});

test("retrieval mode rejects out-of-bounds controls without sending a job", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "retrieval";
  document.getElementById("backend").value = "local";
  document.getElementById("model").value = "fake";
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
  await submit({ preventDefault() {} });
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.match(document.getElementById("message").textContent, /256 and 32768/);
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
