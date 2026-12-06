"use strict";

const byId = (id) => document.getElementById(id);
let token = "";
let baseline = "";
let candidate = "";
let currentJob = "";
let timer = null;
let catalog = null;
let catalogError = "";
let fragmentModel = "";
let jobActive = false;

function message(text) {
  byId("message").textContent = text;
}

async function api(path, options = {}) {
	const headers = {};
	if (token) {
		headers.Authorization = `Bearer ${token}`;
	}
	if (options.body !== undefined) {
		headers["Content-Type"] = "application/json";
	}
  const response = await fetch(`/benchmark/v1${path}`, {
    method: options.method || "GET",
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  if (!response.ok) {
    const error = new Error(`Request failed (${response.status}).`);
    error.status = response.status;
    throw error;
  }
  return response.json();
}

// Admin-session BFF for explicit job mutations only (start, cancel). Reads
// (catalog, history, status) stay on the token-protected /benchmark/v1 helper
// above. The benchmark bearer is injected server-side by the BFF and must
// never appear in these requests; authentication rides on the same-origin
// OIDC session cookie plus the per-session CSRF token.
async function loadAdminOperateSession() {
  const response = await fetch("/admin/api/v1/session", {
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  if (!response.ok) {
    const error = new Error(response.status === 401
      ? "Admin sign-in is required to control benchmark jobs."
      : `Admin session check failed (${response.status}).`);
    error.status = response.status;
    throw error;
  }
  const session = await response.json();
  const roles = Array.isArray(session.roles) ? session.roles : [];
  if (!roles.includes("operate")) {
    const error = new Error("An admin session with the operate role is required to control benchmark jobs.");
    error.status = 403;
    throw error;
  }
  if (typeof session.csrf_token !== "string" || !session.csrf_token) {
    const error = new Error("The admin session has no CSRF token; sign in again before controlling benchmark jobs.");
    error.status = 403;
    throw error;
  }
  return session;
}

async function adminBenchmarkRequest(path, body) {
  const session = await loadAdminOperateSession();
  const headers = { "X-Llama-Catalog-CSRF": session.csrf_token };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  let response;
  try {
    response = await fetch(`/admin/api/v1/benchmark${path}`, {
      method: "POST",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
    });
  } catch (error) {
    // A transport failure can happen after the server accepted the request.
    error.sent = true;
    throw error;
  }
  if (!response.ok) {
    const error = new Error(`Benchmark control request failed (${response.status}).`);
    error.status = response.status;
    // Explicit client/auth/validation errors mean the BFF rejected the
    // operation; server failures may have occurred after it was accepted.
    error.sent = response.status >= 500;
    throw error;
  }
  return response.json();
}

function cell(row, value) {
  const td = document.createElement("td");
  td.textContent = value == null ? "unknown" : String(value);
  row.appendChild(td);
  return td;
}

function heading(parent, value) {
  const h = document.createElement("h4");
  h.textContent = value;
  parent.appendChild(h);
}

function paragraph(parent, value) {
  const p = document.createElement("p");
  p.textContent = value;
  parent.appendChild(p);
}

function table(parent, labels) {
  const wrapper = document.createElement("div");
  wrapper.className = "table-wrap";
  const result = document.createElement("table");
  const head = document.createElement("thead");
  const row = document.createElement("tr");
  for (const label of labels) {
    const th = document.createElement("th");
    th.textContent = label;
    row.appendChild(th);
  }
  head.appendChild(row);
  const body = document.createElement("tbody");
  result.append(head, body);
  wrapper.appendChild(result);
  parent.appendChild(wrapper);
  return body;
}

function displayRun(record) {
  byId("evidence").hidden = false;
  byId("evidence-title").textContent = `Run ${record.run_id}`;
  const content = byId("evidence-content");
  const workloads = record.workloads || [];
  content.replaceChildren();
  paragraph(content, `Status: ${record.status} · ${record.requested.backend} / ${record.requested.model}`);
  paragraph(content, `Requested mode: ${record.requested.workload_mode == null ? "unknown" : String(record.requested.workload_mode)}`);
  paragraph(content, "Requested settings are not proof of effective runtime settings.");
  heading(content, "Workload results");
  renderWorkloadResults(content, workloads, record);
  if (workloads.length === 0) paragraph(content, "No workload evidence was recorded.");
  heading(content, "Sample evidence");
  paragraph(content, "Elapsed time is measured by the benchmark client around each request sequence. Missing proxy observations are unknown.");
  renderSampleEvidence(content, workloads);
  heading(content, "Proxy observations (response-reported)");
  paragraph(content, "Cached tokens and engine timings are reported by the backend for the exact proxy request observation. Prefill/decode rates are derived from backend-reported token counts and durations. Declared cache state is not independently verified. Absent evidence is labeled unknown.");
  renderProxyObservations(content, workloads);
  heading(content, "Limitations");
  renderLimitations(content, record.limitations || []);
}

function renderWorkloadResults(content, workloads, record) {
  const body = table(content, ["Workload", "Samples", "Passed", "Failed", "Not evaluated", "Incomplete"]);
  for (const workload of workloads) {
    const samples = workload.samples || [];
    const row = document.createElement("tr");
    cell(row, workload.name);
    cell(row, `${samples.length} / ${record.requested.repetitions}`);
    cell(row, samples.filter((s) => s.correctness === "passed").length);
    cell(row, samples.filter((s) => s.correctness === "failed").length);
    cell(row, samples.filter((s) => s.correctness === "not_evaluated").length);
    cell(row, samples.filter((s) => s.status !== "completed").length);
    body.appendChild(row);
  }
}

function renderSampleEvidence(content, workloads) {
  const details = table(content, ["Workload", "Iteration", "Status", "Correctness", "Elapsed ms", "Diagnostics", "Transport", "Generation"]);
  for (const workload of workloads) {
    for (const sample of workload.samples || []) {
      const requests = sample.requests || [];
      const row = document.createElement("tr");
      for (const value of [
        workload.name, sample.iteration, sample.status, sample.correctness,
        formatMetric(sample.duration_ms),
        requests.length ? requests.map((r) => r.diagnostic_state || "unknown").join(", ") : "not recorded",
        requests.length ? requests.map((r) => r.proxy_observation?.transport_outcome || "unknown").join(", ") : "not recorded",
        requests.length ? requests.map((r) => r.proxy_observation?.generation_outcome || "unknown").join(", ") : "not recorded",
      ]) cell(row, value);
      details.appendChild(row);
    }
  }
}

function renderLimitations(content, limitations) {
  for (const item of limitations) paragraph(content, item);
}

function formatMetric(value) {
  return typeof value === "number" && Number.isFinite(value) ? value.toFixed(2) : "unknown";
}

function formatInt(value) {
  return typeof value === "number" && Number.isFinite(value) && Number.isInteger(value) ? String(value) : "unknown";
}

function derivedRate(tokens, milliseconds) {
  if (typeof tokens !== "number" || typeof milliseconds !== "number" || !Number.isFinite(tokens) || !Number.isFinite(milliseconds) || tokens < 0 || milliseconds <= 0) return "unknown";
  return ((tokens * 1000) / milliseconds).toFixed(2);
}

function renderProxyObservations(content, workloads) {
  const body = table(content, ["Workload", "Iteration", "Status", "Cached tokens", "Prompt N", "Predicted N", "Prompt ms", "Predicted ms", "Prefill tok/s", "Decode tok/s"]);
  let rows = 0;
  for (const workload of workloads) {
    for (const sample of workload.samples || []) {
      const requests = sample.requests || [];
      if (requests.length === 0) {
        appendUnknownRequestRow(body, workload, sample);
        rows++;
        continue;
      }
      for (const request of requests) {
        appendRequestObservationRow(body, workload, sample, request.proxy_observation || null);
        rows++;
      }
    }
  }
  if (rows === 0) paragraph(content, "No request evidence was recorded.");
}

function appendUnknownRequestRow(body, workload, sample) {
  const row = document.createElement("tr");
  cell(row, workload.name);
  cell(row, sample.iteration);
  cell(row, sample.status);
  for (let index = 0; index < 7; index++) cell(row, "unknown");
  body.appendChild(row);
}

function appendRequestObservationRow(body, workload, sample, observation) {
  const row = document.createElement("tr");
  cell(row, workload.name);
  cell(row, sample.iteration);
  cell(row, sample.status);
  cell(row, observedValue(observation, (entry) => formatInt(entry.cached_tokens)));
  cell(row, observedValue(observation, (entry) => formatInt(entry.prompt_n)));
  cell(row, observedValue(observation, (entry) => formatInt(entry.predicted_n)));
  cell(row, observedValue(observation, (entry) => formatMetric(entry.prompt_ms)));
  cell(row, observedValue(observation, (entry) => formatMetric(entry.predicted_ms)));
  cell(row, observedValue(observation, (entry) => derivedRate(entry.prompt_n, entry.prompt_ms)));
  cell(row, observedValue(observation, (entry) => derivedRate(entry.predicted_n, entry.predicted_ms)));
  body.appendChild(row);
}

function observedValue(observation, format) {
  return observation ? format(observation) : "unknown";
}

function displayComparison(report) {
  byId("evidence").hidden = false;
  byId("evidence-title").textContent = "Run comparison";
  const content = byId("evidence-content");
  content.replaceChildren();
  paragraph(content, `Baseline: ${report.baseline_run_id}`);
  paragraph(content, `Candidate: ${report.candidate_run_id}`);
  paragraph(content, report.interpretation);
  heading(content, "Confounders and unsupported evidence");
  for (const item of report.confounders || []) paragraph(content, item);
  paragraph(content, report.context.per_round_acceptance_state);
  for (const workload of report.workloads || []) {
    renderWorkloadComparison(content, workload);
  }
}

function renderWorkloadComparison(content, workload) {
  heading(content, workload.name);
  const a = workload.coverage.baseline;
  const b = workload.coverage.candidate;
  paragraph(content, `Samples recorded / expected: baseline ${a.samples_recorded} / ${a.samples_expected}${a.recorded ? "" : " (workload missing)"}; candidate ${b.samples_recorded} / ${b.samples_expected}${b.recorded ? "" : " (workload missing)"}.`);
  renderCorrectnessTable(content, workload);
  if (!workload.metrics || workload.metrics.length === 0) {
    paragraph(content, "No performance measurements available.");
    return;
  }
  renderMetricsTable(content, workload);
}

function renderCorrectnessTable(content, workload) {
  const correctness = table(content, ["Side", "Passed", "Failed", "Not evaluated", "Failed samples", "Canceled", "Incomplete transport", "Unknown transport", "Incomplete generation", "Unknown generation", "Truncated"]);
  for (const side of ["baseline", "candidate"]) {
    const row = document.createElement("tr");
    const c = workload.correctness[side];
    const f = workload.failures[side];
    for (const value of [side, c.passed, c.failed, c.not_evaluated, f.failed_samples, f.canceled_samples, f.incomplete_transport, f.unknown_transport, f.incomplete_generation, f.unknown_generation, f.truncated_generation]) cell(row, value);
    correctness.appendChild(row);
  }
}

function renderMetricsTable(content, workload) {
  const metrics = table(content, ["Metric", "Baseline mean (n)", "Candidate mean (n)", "Change", "Attribution"]);
  for (const metric of workload.metrics) {
    const row = document.createElement("tr");
    cell(row, metric.name);
    cell(row, `${formatMetric(metric.baseline.mean)} (${metric.baseline.sample_count})`);
    cell(row, `${formatMetric(metric.candidate.mean)} (${metric.candidate.sample_count})`);
    cell(row, metric.change_percent == null ? "unknown" : `${formatMetric(metric.change_percent)}%`);
    cell(row, metric.attribution);
    metrics.appendChild(row);
  }
}

async function refreshRuns() {
  const result = await api("/runs");
  const rows = byId("runs");
  rows.replaceChildren();
  if (!result.runs.some((run) => run.run_id === baseline)) baseline = "";
  if (!result.runs.some((run) => run.run_id === candidate)) candidate = "";
  for (const run of result.runs) {
    const row = document.createElement("tr");
    cell(row, run.started_at);
    cell(row, `${run.backend} / ${run.model}`);
    cell(row, run.status);
      const inspect = document.createElement("button");
      inspect.type = "button";
      inspect.textContent = publicReadOnlyMode && !token ? "Unlock to inspect" : "View";
      inspect.addEventListener("click", async () => {
        if (publicReadOnlyMode && !token) {
          byId("unlock-panel").hidden = false;
          message("Enter the benchmark token to inspect full reports or run a benchmark.");
          byId("token").focus();
          return;
        }
        try { displayRun(await api(`/runs/${encodeURIComponent(run.run_id)}`)); message(""); }
        catch (error) { message(error.message); }
    });
    const action = document.createElement("td");
    action.appendChild(inspect);
    row.appendChild(action);
    for (const side of ["baseline", "candidate"]) {
      const td = document.createElement("td");
      td.className = "comparison-column";
      const radio = document.createElement("input");
      radio.type = "radio";
      radio.name = side;
      radio.value = run.run_id;
      radio.checked = (side === "baseline" ? baseline : candidate) === run.run_id;
      radio.setAttribute("aria-label", `${side} ${run.run_id}`);
      radio.addEventListener("change", () => {
        if (side === "baseline") baseline = run.run_id;
        else candidate = run.run_id;
        byId("compare").disabled = !baseline || !candidate;
      });
      td.appendChild(radio);
      row.appendChild(td);
    }
    rows.appendChild(row);
  }
  byId("compare").disabled = !baseline || !candidate;
  let historyNote;
  if (result.truncated) {
    historyNote = "Showing at most 100 reports, selected by file modification time.";
  } else if (result.runs.length) {
    historyNote = "Select a report to inspect it or choose two runs to compare.";
  } else {
    historyNote = "No saved reports.";
  }
  byId("history-note").textContent = historyNote;
}

let publicReadOnlyMode = false;

async function enterPublicReadOnlyView() {
  if (document.documentElement.dataset.publicReadOnly !== "true") return;
  publicReadOnlyMode = true;
  try {
    await refreshRuns();
    byId("unlock-panel").hidden = true;
    byId("workspace").hidden = false;
    byId("workspace").classList.add("read-only");
    byId("run-panel").hidden = true;
    byId("job-panel").hidden = true;
    byId("compare").hidden = true;
    byId("read-only-note").hidden = false;
    byId("connection").textContent = "READ ONLY";
    byId("history-note").textContent = "Saved run summaries are visible without a token. Unlock to inspect full reports or compare runs.";
  } catch (error) {
    publicReadOnlyMode = false;
    if (error.status !== 401) message(error.message);
  }
}

async function refreshJob() {
  clearTimeout(timer);
  let job;
  try {
    job = await api("/jobs/current");
  } catch (error) {
    if (error.status !== 404) throw error;
    currentJob = "";
    jobActive = false;
    byId("job-state").textContent = "No active job";
    byId("cancel").hidden = true;
    syncStartAvailability();
    return;
  }
  currentJob = job.id;
  byId("job-state").textContent = job.state.toUpperCase();
  let jobDetail;
  if (job.error_code) {
    const reportRef = job.run_id ? `; inspect report ${job.run_id} before retrying` : "";
    jobDetail = `Job ${job.id}: ${job.error_code}${reportRef}`;
  } else {
    const reportRef = job.run_id ? ` · report ${job.run_id}` : "";
    jobDetail = `Job ${job.id}${reportRef}`;
  }
  byId("job-detail").textContent = jobDetail;
  const active = job.state === "running" || job.state === "canceling";
  jobActive = active;
  byId("cancel").hidden = !active;
  byId("cancel").disabled = job.state === "canceling";
  syncStartAvailability();
  if (active) {
    timer = setTimeout(() => refreshJob().catch((error) => message(error.message)), 2000);
  } else {
    await refreshRuns();
  }
}

// Returns the raw (still percent-encoded) value carried by a `model` part,
// or null when the part does not carry a model key.
function rawFragmentValue(part) {
  const separator = part.indexOf("=");
  const key = separator === -1 ? part : part.slice(0, separator);
  if (key !== "model") return null;
  return separator === -1 ? "" : part.slice(separator + 1);
}

// Enforces the emptiness and maximum-length rules on the decoded value.
function validatedFragmentValue(value) {
  if (!value || value.length > 256) return "";
  return value;
}

// Parses an optional URL fragment of the form `#model=<encoded public model ID>`
// (never sent to the server). Unknown keys are ignored; a duplicate `model` key,
// malformed percent-encoding, an empty value, or a value longer than 256
// characters is rejected. Returns "" when nothing usable is present.
function parseModelFromFragment(hash) {
  if (typeof hash !== "string" || !hash.startsWith("#")) return "";
  const body = hash.slice(1);
  if (!body) return "";
  let value = null;
  for (const part of body.split("&")) {
    if (!part) continue;
    const raw = rawFragmentValue(part);
    if (raw === null) continue;
    if (value !== null) return "";
    const decoded = decodeFragmentValue(raw);
    if (decoded === null) return "";
    value = decoded;
  }
  return validatedFragmentValue(value === null ? "" : value);
}

// Returns the decoded value, or null when percent-decoding fails.
function decodeFragmentValue(raw) {
  try {
    return decodeURIComponent(raw);
  } catch {
    return null;
  }
}

fragmentModel = parseModelFromFragment(window.location?.hash);

function appendOption(select, value, label) {
  const option = document.createElement("option");
  option.value = value;
  option.textContent = label;
  select.appendChild(option);
}

function findBackend(backendID) {
  return (catalog?.backends || []).find((entry) => entry.backend_id === backendID) || null;
}

function modelsForBackend(backend) {
  return Array.isArray(backend?.models)
    ? backend.models.filter((model) => model && typeof model.public_id === "string")
    : [];
}

function populateBackendSelect(preferredBackend) {
  const select = byId("backend");
  select.replaceChildren();
  appendOption(select, "", "Select a backend");
  for (const backend of catalog?.backends || []) {
    const label = backend.prefix ? `${backend.backend_id} (${backend.prefix})` : backend.backend_id;
    appendOption(select, backend.backend_id, label);
  }
  select.disabled = !catalog;
  if (preferredBackend && findBackend(preferredBackend)) select.value = preferredBackend;
  populateModelSelect(select.value);
}

function populateModelSelect(backendID) {
  const select = byId("model");
  select.replaceChildren();
  appendOption(select, "", backendID ? "Select a model" : "Select a backend first");
  const backend = findBackend(backendID);
  const models = modelsForBackend(backend);
  for (const model of models) appendOption(select, model.public_id, model.public_id);
  select.disabled = !backend;
  byId("model-count").textContent = backend
    ? `${models.length} model(s) in the cached catalog for ${backend.backend_id}.`
    : "";
}

function renderCatalogNote() {
  const note = byId("catalog-note");
  const backends = catalog?.backends || [];
  if (!catalog) {
    note.textContent = catalogError ? `Catalog unavailable: ${catalogError}` : "";
    return;
  }
  if (backends.length === 0) {
    note.textContent = "Cached catalog is empty; no backends or models are selectable. Nothing was fetched from a backend.";
    return;
  }
  const times = backends.map((entry) => entry.fetched_at).filter((value) => typeof value === "string" && value);
  if (times.length === 0) {
    note.textContent = "Catalog cache fetch time is unknown for every backend; treat freshness as unverified.";
    return;
  }
  const neverFetched = backends.length - times.length;
  const freshness = neverFetched === 0
    ? ""
    : ` Freshness is unknown for ${neverFetched} backend(s) that have never fetched successfully.`;
  note.textContent = `Latest successful catalog fetch: ${times.sort().at(-1)}.${freshness} Discovery is not readiness; preflight verifies ready evidence before inference.`;
}

async function loadCatalog() {
  const previousBackend = byId("backend").value;
  const previousModel = byId("model").value;
  try {
    catalog = await api("/catalog");
    catalogError = "";
    populateBackendSelect(previousBackend);
    const selectedBackend = findBackend(byId("backend").value);
    if (previousModel && modelsForBackend(selectedBackend).some((model) => model.public_id === previousModel)) {
      byId("model").value = previousModel;
    }
    renderCatalogNote();
    if (fragmentModel) {
      const backend = (catalog.backends || []).find((entry) => modelsForBackend(entry).some((model) => model.public_id === fragmentModel));
      if (backend) {
        byId("backend").value = backend.backend_id;
        populateModelSelect(backend.backend_id);
        byId("model").value = fragmentModel;
        message(`Model "${fragmentModel}" pre-selected from a catalog link. Give explicit consent; catalog presence is not readiness or effective activation.`);
      } else {
        message(`Pre-selected model "${fragmentModel}" is not in the cached catalog. Choose a backend and model from the lists; nothing was started.`);
      }
      fragmentModel = "";
    }
    syncStartAvailability();
    return true;
  } catch (error) {
    catalog = null;
    catalogError = error.message;
    byId("backend").replaceChildren();
    byId("model").replaceChildren();
    byId("backend").disabled = true;
    byId("model").disabled = true;
    byId("model-count").textContent = "";
    renderCatalogNote();
    message(`Catalog discovery failed: ${error.message} The backend and model lists stay unavailable until a refresh succeeds; no run was started.`);
    syncStartAvailability();
    return false;
  }
}

function syncStartAvailability() {
  const selected = modelsForBackend(findBackend(byId("backend").value)).some((model) => model.public_id === byId("model").value);
  byId("start").disabled = jobActive || !catalog || !selected;
}

byId("backend").addEventListener("change", () => {
  populateModelSelect(byId("backend").value);
  syncStartAvailability();
});
byId("model").addEventListener("change", syncStartAvailability);

byId("refresh-catalog").addEventListener("click", async () => {
  byId("refresh-catalog").disabled = true;
  const ok = await loadCatalog();
  byId("refresh-catalog").disabled = false;
  if (ok) message("Cached catalog refreshed. Discovery is not readiness; nothing was started.");
});

function updateRetrievalControlsVisibility() {
  const retrieval = byId("workload-mode").value === "retrieval";
  byId("retrieval-controls").hidden = !retrieval;
}
byId("workload-mode").addEventListener("change", updateRetrievalControlsVisibility);
updateRetrievalControlsVisibility();

byId("unlock-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (!window.isSecureContext) return;
  token = byId("token").value;
  byId("token").value = "";
  try {
    await refreshRuns();
    await refreshJob();
    publicReadOnlyMode = false;
    byId("unlock-panel").hidden = true;
    byId("workspace").hidden = false;
    byId("workspace").classList.remove("read-only");
    byId("run-panel").hidden = false;
    byId("job-panel").hidden = false;
    byId("compare").hidden = false;
    byId("read-only-note").hidden = true;
    byId("connection").textContent = "UNLOCKED";
    message("");
    // Discovery is token-gated and cache-only; it never runs in the public read-only view.
    await loadCatalog();
  } catch (error) {
    token = "";
    message(error.message);
  }
});

byId("run-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (!byId("consent").checked) return;
  const backendID = byId("backend").value;
  const modelID = byId("model").value;
  if (!backendID || !modelID || !modelsForBackend(findBackend(backendID)).some((model) => model.public_id === modelID)) {
    message("Select a backend and one of its catalog models before starting. Nothing was sent.");
    return;
  }
  byId("start").disabled = true;
  try {
    const mode = byId("workload-mode").value || "standard";
    const body = {
      backend: backendID, model: modelID,
      repetitions: Number(byId("repetitions").value), max_output_tokens: Number(byId("max-output").value),
      temperature: Number(byId("temperature").value), top_p: Number(byId("top-p").value),
      time_budget_seconds: Number(byId("time-budget").value), token_budget: Number(byId("token-budget").value),
      cache_state: byId("cache-state").value, workload_mode: mode, allow_interference: true,
    };
    if (mode === "retrieval") {
      const target = Number(byId("prompt-target-tokens").value);
      const position = Number(byId("needle-position").value);
      const seed = Number(byId("seed").value);
      const corpus = byId("corpus-style").value;
      if (!Number.isInteger(target) || target < 256 || target > 32768) throw new Error("Prompt target tokens must be an integer between 256 and 32768.");
      if (!Number.isFinite(position) || position < 0 || position > 1) throw new Error("Needle position must be between 0 and 1.");
      if (!Number.isInteger(seed) || seed < 0 || seed > 999999999) throw new Error("Seed must be an integer between 0 and 999999999.");
      if (!["repetitive", "technical", "code", "mixed"].includes(corpus)) throw new Error("Corpus style is not recognized.");
      body.prompt_target_tokens = target;
      body.needle_position = position;
      body.corpus_style = corpus;
      body.seed = seed;
    }
    const job = await adminBenchmarkRequest("/jobs", body);
    currentJob = job.id;
    byId("consent").checked = false;
    message("Run accepted. Readiness is checked before any inference request.");
    await refreshJob();
  } catch (error) {
    syncStartAvailability();
    message(error.sent
      ? `${error.message} The outcome may be unknown; refresh job status before considering a retry.`
      : error.message);
  }
});

byId("cancel").addEventListener("click", async () => {
  if (!currentJob) return;
  try {
    await adminBenchmarkRequest(`/jobs/${encodeURIComponent(currentJob)}/cancel`);
    message("Cancellation requested. A partial report may be saved.");
    await refreshJob();
  } catch (error) {
    message(error.sent
      ? `${error.message} The outcome may be unknown; refresh job status before retrying.`
      : error.message);
  }
});

byId("refresh").addEventListener("click", () => refreshRuns().catch((error) => message(error.message)));
byId("refresh-job").addEventListener("click", () => refreshJob().then(() => message("Job status refreshed.")).catch((error) => message(error.message)));
byId("compare").addEventListener("click", async () => {
  if (!baseline || !candidate) return;
  try {
    displayComparison(await api("/compare", { method: "POST", body: { baseline, candidate } }));
    message("");
  } catch (error) { message(error.message); }
});

if (!window.isSecureContext) {
  byId("security-warning").hidden = false;
  byId("unlock-form").querySelector("button").disabled = true;
} else {
  await enterPublicReadOnlyView();
}
