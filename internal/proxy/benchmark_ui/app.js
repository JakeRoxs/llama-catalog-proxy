"use strict";

const byId = (id) => document.getElementById(id);
let baseline = "";
let candidate = "";
const exportSelection = new Set();
let currentJob = "";
let timer = null;
// Generation the pending poll timer was scheduled under; a stale-generation
// timer is replaced instead of stacked so only one timer is ever pending.
let timerGeneration = -1;
let catalog = null;
let catalogError = "";
let fragmentModel = "";
let jobActive = false;
let publicReadOnlyMode = false;
// Admin OIDC session state: null when signed out, otherwise the
// /admin/api/v1/session payload (subject, roles, csrf_token).
let session = null;
let sessionState = "loading";
// Incremented on every auth-state transition so in-flight reads started
// under a previous state cannot re-render protected UI afterwards.
let authGeneration = 0;
// Job polling is a bounded read loop: a fixed cadence, transient read
// failures retried at most MAX_TRANSIENT_FAILURES consecutive times, and no
// mutation ever retried on this path.
let pollIntervalMs = 2000;
let transientFailures = 0;
const MAX_TRANSIENT_FAILURES = 5;
// Notices are transient: each one auto-clears after NOTICE_TIMEOUT_MS and
// carries an explicit dismiss control.
let noticeTimeoutMs = 12000;
let noticeTimer = null;

function publicReadOnlyFlagEnabled() {
  return document.documentElement.dataset.publicReadOnly === "true";
}

// Renders a notice in the live region. Every notice is transient: it clears
// automatically after NOTICE_TIMEOUT_MS and can be dismissed explicitly.
// Empty text hides the notice bar entirely.
function message(text) {
  clearTimeout(noticeTimer);
  noticeTimer = null;
  byId("message").textContent = text;
  const bar = byId("message-bar");
  bar.hidden = !text;
  if (text) noticeTimer = setTimeout(dismissNotice, noticeTimeoutMs);
}

function dismissNotice() {
  clearTimeout(noticeTimer);
  noticeTimer = null;
  byId("message").textContent = "";
  byId("message-bar").hidden = true;
}

function sessionRoles() {
  return Array.isArray(session?.roles) ? session.roles : [];
}

function hasRole(role) {
  return sessionRoles().includes(role);
}

// Reads (catalog, run history, job status) ride the same-origin admin
// session cookie on the /benchmark/v1 routes; no bearer token exists.
async function api(path, options = {}) {
  const headers = {};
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

// Comparison is a session-gated read; it posts to /benchmark/v1/compare
// with the per-session CSRF token and never retries on failure.
async function compareRequest(body) {
  if (!session || !hasRole("view")) {
    const error = new Error("An admin session with the view role is required to compare runs.");
    error.status = 403;
    throw error;
  }
  if (typeof session.csrf_token !== "string" || !session.csrf_token) {
    const error = new Error("The admin session has no CSRF token; sign in again before comparing runs.");
    error.status = 403;
    throw error;
  }
  const response = await fetch("/benchmark/v1/compare", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Llama-Catalog-CSRF": session.csrf_token,
    },
    body: JSON.stringify(body),
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  if (!response.ok) {
    const error = new Error(`Comparison request failed (${response.status}).`);
    error.status = response.status;
    throw error;
  }
  return response.json();
}

async function exportSelectedRuns() {
  if (!session || !hasRole("view") || !session.csrf_token) {
    throw new Error("An admin session with the view role is required to export runs.");
  }
  if (exportSelection.size < 1 || exportSelection.size > 20) {
    throw new Error("Select between 1 and 20 runs for CSV export.");
  }
  const response = await fetch("/benchmark/v1/runs/export", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Llama-Catalog-CSRF": session.csrf_token,
    },
    body: JSON.stringify({ run_ids: Array.from(exportSelection) }),
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  if (!response.ok) throw new Error(`CSV export failed (${response.status}).`);
  const blob = await response.blob();
  const url = window.URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = "benchmark-runs-v1.csv";
  link.hidden = true;
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.URL.revokeObjectURL(url);
}

// Admin-session BFF for explicit job mutations only (start, cancel). Reads
// stay on the session-gated /benchmark/v1 helper above. Authentication rides
// on the same-origin OIDC session cookie plus the per-session CSRF token.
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
  const current = await response.json();
  const roles = Array.isArray(current.roles) ? current.roles : [];
  if (!roles.includes("operate")) {
    const error = new Error("An admin session with the operate role is required to control benchmark jobs.");
    error.status = 403;
    throw error;
  }
  if (typeof current.csrf_token !== "string" || !current.csrf_token) {
    const error = new Error("The admin session has no CSRF token; sign in again before controlling benchmark jobs.");
    error.status = 403;
    throw error;
  }
  return current;
}

async function adminBenchmarkRequest(path, body) {
  const current = await loadAdminOperateSession();
  const headers = { "X-Llama-Catalog-CSRF": current.csrf_token };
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
  if (record.requested.tool_choice) {
    paragraph(content, `Requested tool_choice for tool_round_trip: ${String(record.requested.tool_choice)} (request intent; server-side behavior is not independently verified).`);
  }
  if (Array.isArray(record.requested_workloads)) {
    paragraph(content, `Requested workloads: ${record.requested_workloads.map((item) => item.name).join(", ") || "none"}`);
  }
  if (Array.isArray(record.effective_workloads)) {
    paragraph(content, `Effective workloads: ${record.effective_workloads.map((item) => item.name).join(", ") || "none"}`);
  }
  paragraph(content, "Requested settings are not proof of effective runtime settings.");
  heading(content, "Workload results");
  renderWorkloadResults(content, workloads, record);
  if (workloads.length === 0) paragraph(content, "No workload evidence was recorded.");
  renderInputMediaEvidence(content, workloads);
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
  const body = table(content, ["Workload", "Selection", "Samples", "Passed", "Failed", "Not evaluated", "Incomplete"]);
  for (const workload of workloads) {
    const samples = workload.samples || [];
    const skipped = workload.skipped && typeof workload.skipped === "object";
    const row = document.createElement("tr");
    cell(row, workload.name);
    cell(row, skipped ? `skipped: ${workload.skipped.reason || "unknown reason"}` : "effective");
    cell(row, skipped ? "0 / 0" : `${samples.length} / ${record.requested.repetitions}`);
    cell(row, samples.filter((s) => s.correctness === "passed").length);
    cell(row, samples.filter((s) => s.correctness === "failed").length);
    cell(row, samples.filter((s) => s.correctness === "not_evaluated").length);
    cell(row, samples.filter((s) => s.status !== "completed").length);
    body.appendChild(row);
  }
}

// Vision workloads persist bounded fixture media measurements only. The
// benchmark client records no image-token count and no vision backend
// identity, so those two columns are always "not reported" rather than zero
// or inferred from catalog metadata.
function renderInputMediaEvidence(content, workloads) {
  const measured = workloads.filter((workload) => workload?.input_media);
  if (measured.length === 0) return;
  heading(content, "Input media evidence");
  paragraph(content, "Encoding, dimensions, and PNG file bytes come from the benchmark fixture before base64 transport encoding. The vision backend and image-token count are not reported by the benchmark client and remain unknown.");
  const body = table(content, ["Workload", "Encoding", "Width", "Height", "PNG bytes", "Image tokens", "Vision backend"]);
  for (const workload of measured) {
    const media = workload.input_media;
    const row = document.createElement("tr");
    cell(row, workload.name);
    cell(row, formatText(media.encoding));
    cell(row, formatInt(media.width));
    cell(row, formatInt(media.height));
    cell(row, formatInt(media.encoded_bytes));
    cell(row, "not reported");
    cell(row, "not reported");
    body.appendChild(row);
  }
}

function renderSampleEvidence(content, workloads) {
  renderRequestSampleEvidence(content, workloads);
  renderStreamingSampleEvidence(content, workloads);
}

function renderRequestSampleEvidence(content, workloads) {
  const details = table(content, ["Workload", "Iteration", "Status", "Correctness", "Elapsed ms", "Diagnostics", "Transport", "Generation"]);
  for (const workload of workloads) {
    for (const sample of workload.samples || []) {
      appendRequestSampleRow(details, workload, sample);
    }
  }
}

function appendRequestSampleRow(details, workload, sample) {
  const requests = sample.requests || [];
  const requestValues = requests.length
    ? requests.map((request) => ({
      diagnostic: request.diagnostic_state || "unknown",
      transport: request.proxy_observation?.transport_outcome || "unknown",
      generation: request.proxy_observation?.generation_outcome || "unknown",
    }))
    : null;
  const row = document.createElement("tr");
  for (const value of [
    workload.name, sample.iteration, sample.status, sample.correctness,
    formatMetric(sample.duration_ms),
    requestValues ? requestValues.map((request) => request.diagnostic).join(", ") : "not recorded",
    requestValues ? requestValues.map((request) => request.transport).join(", ") : "not recorded",
    requestValues ? requestValues.map((request) => request.generation).join(", ") : "not recorded",
  ]) cell(row, value);
  details.appendChild(row);
}

function renderStreamingSampleEvidence(content, workloads) {
  heading(content, "Streaming measurements");
  paragraph(content, "Streaming timings are client-observed relative to request start; unavailable event types remain unknown.");
  const streamTable = table(content, ["Workload", "Iteration", "Request", "Response start ms", "First output ms", "First reasoning ms", "First answer ms", "Stream end ms", "Finish reason", "Prompt tokens", "Completion tokens", "Draft tokens", "Draft accepted", "Error"]);
  for (const workload of workloads) {
    for (const sample of workload.samples || []) {
      for (let index = 0; index < (sample.requests || []).length; index++) {
        appendStreamingRequestRow(streamTable, workload, sample, index);
      }
    }
  }
}

function appendStreamingRequestRow(streamTable, workload, sample, index) {
  const request = sample.requests[index];
  const row = document.createElement("tr");
  for (const value of [
    workload.name, sample.iteration, index + 1,
    formatMetric(request.response_start_ms), formatMetric(request.first_output_ms),
    formatMetric(request.first_reasoning_ms), formatMetric(request.first_answer_ms),
    formatMetric(request.stream_end_ms), request.finish_reason || "unknown",
    formatInt(request.stream_prompt_tokens), formatInt(request.stream_completion_tokens),
    formatInt(request.draft_tokens), formatInt(request.draft_tokens_accepted),
    request.error_class || "none",
  ]) cell(row, value);
  streamTable.appendChild(row);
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

function formatText(value) {
  return typeof value === "string" && value.trim() !== "" ? value : "unknown";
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
  const generation = authGeneration;
  const result = await api("/runs");
  if (generation !== authGeneration) return;
  const rows = byId("runs");
  rows.replaceChildren();
  syncExportControls(result);
  for (const run of result.runs) {
    appendRunRow(byId("runs"), run, result);
  }
  byId("compare").disabled = !baseline || !candidate;
  byId("history-note").textContent = historyNoteFor(result);
}

// syncExportControls reconciles the export selection against the live run
// list and refreshes the export button state.
function syncExportControls(result) {
  for (const selected of Array.from(exportSelection)) {
    if (!result.runs.some((run) => run.run_id === selected)) exportSelection.delete(selected);
  }
  byId("export-selected").hidden = publicReadOnlyMode || !hasRole("view");
  byId("export-selected").disabled = exportSelection.size === 0;
  if (!result.runs.some((run) => run.run_id === baseline)) baseline = "";
  if (!result.runs.some((run) => run.run_id === candidate)) candidate = "";
}

// appendRunRow renders one run summary row, including the inspect button, the
// CSV export checkbox, and the baseline/candidate radios.
function appendRunRow(rows, run, result) {
  const row = document.createElement("tr");
  cell(row, run.started_at);
  cell(row, `${run.backend} / ${run.model}`);
  cell(row, run.status);
  row.appendChild(runInspectCell(run, result));
  row.appendChild(runExportCell(run));
  for (const side of ["baseline", "candidate"]) {
    row.appendChild(runSideCell(side, run));
  }
  rows.appendChild(row);
}

// runInspectCell builds the inspect button cell for a run row.
function runInspectCell(run, result) {
  const td = document.createElement("td");
  const inspect = document.createElement("button");
  inspect.type = "button";
  inspect.textContent = publicReadOnlyMode ? "Sign in to inspect" : "View";
  inspect.addEventListener("click", async () => {
    if (publicReadOnlyMode) {
      byId("signin-panel").hidden = false;
      message("Sign in with the administrator identity provider to inspect full reports or run benchmarks.");
      return;
    }
    const generation = authGeneration;
    try {
      const record = await api(`/runs/${encodeURIComponent(run.run_id)}`);
      if (generation !== authGeneration) return;
      displayRun(record);
      message("");
    } catch (error) {
      if (generation !== authGeneration) return;
      handleSessionExpiry(error);
    }
  });
  td.appendChild(inspect);
  return td;
}

// runExportCell builds the CSV export checkbox cell for a run row. The cap of
// 20 selected runs is enforced here.
function runExportCell(run) {
  const td = document.createElement("td");
  const exportCheckbox = document.createElement("input");
  exportCheckbox.type = "checkbox";
  exportCheckbox.setAttribute("aria-label", `Select ${run.run_id} for CSV export`);
  exportCheckbox.checked = exportSelection.has(run.run_id);
  exportCheckbox.disabled = publicReadOnlyMode || !hasRole("view");
  exportCheckbox.addEventListener("change", () => {
    if (exportCheckbox.checked && exportSelection.size >= 20) {
      exportCheckbox.checked = false;
      message("CSV export is limited to 20 selected runs.");
      return;
    }
    if (exportCheckbox.checked) exportSelection.add(run.run_id);
    else exportSelection.delete(run.run_id);
    byId("export-selected").disabled = exportSelection.size === 0;
  });
  td.appendChild(exportCheckbox);
  return td;
}

// runSideCell builds the baseline or candidate radio cell for a run row.
function runSideCell(side, run) {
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
  return td;
}

// historyNoteFor picks the notice text for the run history list.
function historyNoteFor(result) {
  if (result.truncated) {
    return "Showing at most 100 reports, selected by file modification time.";
  }
  if (result.runs.length) {
    return "Select a report to inspect it or choose two runs to compare.";
  }
  return "No saved reports.";
}

async function enterPublicReadOnlyView() {
  if (document.documentElement.dataset.publicReadOnly !== "true") return;
  publicReadOnlyMode = true;
  try {
    await refreshRuns();
    byId("signin-panel").hidden = true;
    byId("workspace").hidden = false;
    byId("workspace").classList.add("read-only");
    byId("run-panel").hidden = true;
    byId("job-panel").hidden = true;
    byId("compare").hidden = true;
    byId("read-only-note").hidden = false;
    byId("connection").textContent = "READ ONLY";
    byId("history-note").textContent = "Saved run summaries are visible without a session. Sign in to inspect full reports or compare runs.";
  } catch (error) {
    publicReadOnlyMode = false;
    if (error.status !== 401) message(error.message);
  }
}

async function refreshJob() {
  clearTimeout(timer);
  timer = null;
  const generation = authGeneration;
  let job;
  try {
    job = await api("/jobs/current");
  } catch (error) {
    if (error.status !== 404) throw error;
    if (generation !== authGeneration) return;
    currentJob = "";
    jobActive = false;
    byId("job-state").textContent = "No active job";
    byId("cancel").hidden = true;
    syncStartAvailability();
    return;
  }
  if (generation !== authGeneration) return;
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
  byId("cancel").hidden = !active || !hasRole("operate");
  byId("cancel").disabled = job.state === "canceling";
  syncStartAvailability();
  if (active) {
    transientFailures = 0;
    scheduleJobPoll();
  } else {
    // Terminal state: refresh the persisted report list so a completed or
    // failed run appears without a manual refresh. A failing history read
    // re-enters the shared bounded retry policy; the counter is deliberately
    // NOT reset here so persistent failures stop after MAX attempts.
    await refreshRuns();
  }
}

// Classifies a failed job-status or history read taken by the poll loop.
// 401 expires the session without retry; other explicit client errors are
// reported once without retry; transport failures and 5xx re-enter the
// bounded cadence. The budget resets on any successful active read.
function handlePollReadFailure(error) {
  if (error.status === 401) {
    transientFailures = 0;
    handleSessionExpiry(error);
    return;
  }
  if (!isTransientReadFailure(error)) {
    transientFailures = 0;
    message(error.message);
    return;
  }
  transientFailures += 1;
  if (transientFailures > MAX_TRANSIENT_FAILURES) {
    transientFailures = 0;
    message(`Job status polling stopped: ${error.message} Use Refresh status to retry.`);
    return;
  }
  scheduleJobPoll();
}

function isTransientReadFailure(error) {
  if (error.status === undefined) return true;
  return error.status === 408 || error.status === 429 || error.status >= 500;
}

// Reads the job status once after an accepted mutation (start or cancel).
// A failed read re-enters the shared bounded retry policy instead of
// surfacing a hard error: the job was already accepted, and the mutation
// itself is never retried here.
async function refreshJobAfterMutation() {
  const generation = authGeneration;
  try {
    await refreshJob();
  } catch (error) {
    if (generation !== authGeneration) return;
    handlePollReadFailure(error);
  }
}

// Schedules the next job-status poll. The cadence is fixed; a transient read
// failure is retried up to MAX_TRANSIENT_FAILURES consecutive times before
// giving up. Only reads are retried; mutations never take this path. At most
// one timer is ever pending: a second schedule for the current generation is
// dropped and a stale-generation timer is replaced, so overlapping manual and
// automatic reads cannot stack timers.
function scheduleJobPoll() {
  if (timer !== null && timerGeneration === authGeneration) return;
  if (timer !== null) clearTimeout(timer);
  timerGeneration = authGeneration;
  const pollingGeneration = authGeneration;
  timer = setTimeout(async () => {
    timer = null;
    if (pollingGeneration !== authGeneration) return;
    if (sessionState !== "view-only" && sessionState !== "operator") return;
    try {
      await refreshJob();
    } catch (error) {
      if (pollingGeneration !== authGeneration) return;
      handlePollReadFailure(error);
    }
  }, pollIntervalMs);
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
  const generation = authGeneration;
  const previousBackend = byId("backend").value;
  const previousModel = byId("model").value;
  try {
    const loaded = await api("/catalog");
    if (generation !== authGeneration) return false;
    catalog = loaded;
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
    if (generation !== authGeneration) return false;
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
  byId("start").disabled = jobActive || !catalog || !selected || !hasRole("operate");
  byId("operate-note").hidden = sessionState !== "view-only";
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

// Fixed workload modes pin their own bounds; the server enforces the same
// bounds, so the pin exists to keep the form honest rather than to protect
// against a malformed request.
const VISION_REPETITIONS = 1;
const VISION_MAX_OUTPUT_TOKENS = 32;
const STREAMING_MAX_OUTPUT_TOKENS = 128;
const DEFAULT_MAX_OUTPUT_TOKENS = 64;

// True only while vision mode has pinned max output. Leaving the mode restores
// the editable range without clobbering a value the operator chose
// independently of the pin.
let maxOutputPinnedByVision = false;
let maxOutputBeforeVision = null;
let streamingBeforeVision = false;

function updateModeControlsVisibility() {
  const mode = byId("workload-mode").value;
  const retrieval = mode === "retrieval";
  const stress = mode === "stress";
  const cacheSequence = mode === "cache-sequence";
  const vision = mode === "vision";
  byId("tool-choice-control").hidden = mode !== "standard";
  byId("retrieval-controls").hidden = !retrieval;
  byId("stress-controls").hidden = !stress;
  byId("vision-controls").hidden = !vision;
  byId("stress-acknowledgement").checked = false;
  byId("vision-acknowledgement").checked = false;
  const repetitions = byId("repetitions");
  const note = byId("repetitions-note");
  const maxOutput = byId("max-output");
  const streaming = byId("streaming");
  if (stress) {
    repetitions.value = "16";
    repetitions.max = "16";
    repetitions.disabled = true;
    note.textContent = "Fixed at 16 serial requests.";
  } else if (cacheSequence) {
    repetitions.value = "3";
    repetitions.max = "3";
    repetitions.disabled = true;
    note.textContent = "Fixed at 3 serial requests.";
  } else if (vision) {
    repetitions.value = String(VISION_REPETITIONS);
    repetitions.max = String(VISION_REPETITIONS);
    repetitions.disabled = true;
    if (!maxOutputPinnedByVision) {
      maxOutputBeforeVision = maxOutput.value;
      streamingBeforeVision = streaming.checked;
    }
    maxOutput.value = String(VISION_MAX_OUTPUT_TOKENS);
    maxOutput.max = String(VISION_MAX_OUTPUT_TOKENS);
    maxOutput.disabled = true;
    // Streaming is unsupported in vision mode, so the opt-in is pinned off.
    streaming.checked = false;
    streaming.disabled = true;
    maxOutputPinnedByVision = true;
    note.textContent = `Fixed at 1 request with a ${VISION_MAX_OUTPUT_TOKENS}-token output limit. Streaming is not available.`;
  } else {
    repetitions.max = "3";
    repetitions.disabled = false;
    if (Number(repetitions.value) > 3) repetitions.value = "1";
    maxOutput.max = String(STREAMING_MAX_OUTPUT_TOKENS);
    maxOutput.disabled = false;
    if (maxOutputPinnedByVision) {
      maxOutput.value = maxOutputBeforeVision || String(DEFAULT_MAX_OUTPUT_TOKENS);
      streaming.checked = streamingBeforeVision;
      maxOutputPinnedByVision = false;
      maxOutputBeforeVision = null;
    }
    streaming.disabled = false;
    note.textContent = "";
  }
}
byId("workload-mode").addEventListener("change", updateModeControlsVisibility);
updateModeControlsVisibility();

async function loadSession() {
  const response = await fetch("/admin/api/v1/session", {
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  authGeneration += 1;
  if (response.status === 401) {
    session = null;
    sessionState = "anonymous";
    return;
  }
  if (!response.ok) {
    const error = new Error(`Admin session check failed (${response.status}).`);
    error.status = response.status;
    throw error;
  }
  session = await response.json();
  if (!hasRole("view")) {
    sessionState = "denied";
    return;
  }
  sessionState = hasRole("operate") ? "operator" : "view-only";
}

// Clears rendered run evidence, history rows, and job detail so a state
// transition never leaves stale protected data visible.
function clearRenderedState() {
  clearTimeout(timer);
  timer = null;
  transientFailures = 0;
  dismissNotice();
  baseline = "";
  candidate = "";
  currentJob = "";
  jobActive = false;
  catalog = null;
  catalogError = "";
  byId("runs").replaceChildren();
  byId("evidence-content").replaceChildren();
  byId("evidence").hidden = true;
  byId("job-state").textContent = "No active job";
  byId("job-detail").textContent = "Run status is available only during this proxy process. Saved reports persist separately.";
  byId("cancel").hidden = true;
  byId("backend").replaceChildren();
  byId("model").replaceChildren();
  byId("backend").disabled = true;
  byId("model").disabled = true;
  byId("model-count").textContent = "";
}

function showProtectedUi(show) {
  byId("workspace").hidden = !show;
  byId("run-panel").hidden = !show;
  byId("job-panel").hidden = !show;
  byId("compare").hidden = !show;
}

// Maps the session state to the role suffix shown in the session label.
// Kept flat so no nested conditional chains appear in the label rendering.
function sessionRoleLabel() {
  if (sessionState === "operator") return "operator";
  if (sessionState === "view-only") return "view";
  return "no view role";
}

function applySessionState() {
  const signedIn = session !== null;
  const canRead = sessionState === "view-only" || sessionState === "operator";
  byId("signin-link").hidden = sessionState !== "anonymous";
  // Sign-out stays available for every signed-in state, including denied.
  byId("signout-form").hidden = !signedIn;
  const label = byId("session-label");
  label.hidden = !signedIn;
  if (signedIn) {
    label.textContent = `${session.subject} · ${sessionRoleLabel()}`;
    byId("csrf-signout").value = typeof session.csrf_token === "string" ? session.csrf_token : "";
  }
  if (!canRead) {
    // Clear first so the dismissible notice below is not wiped by the
    // state transition.
    clearRenderedState();
    showProtectedUi(false);
  }
  if (sessionState === "denied") {
    message("This account does not have the view role for the Benchmark Lab.");
  }
}

// Surfaces an expired or missing session without retrying the failed
// request, and hides every protected surface behind it.
function handleSessionExpiry(error) {
  if (error.status === 401) {
    authGeneration += 1;
    session = null;
    sessionState = "anonymous";
    applySessionState();
    message("The admin session expired. Sign in again to continue.");
    return;
  }
  message(error.message);
}

async function refreshAfterSession() {
  const generation = authGeneration;
  try {
    await refreshRuns();
  } catch (error) {
    handleSessionExpiry(error);
    return;
  }
  if (generation !== authGeneration) return;
  try {
    await refreshJob();
  } catch (error) {
    handleSessionExpiry(error);
    return;
  }
  if (generation !== authGeneration) return;
  await loadCatalog();
}

async function initialize() {
  // Probe the session first: a valid OIDC session reaches the protected UI
  // regardless of the public-read-only flag. Only anonymous visitors (and
  // signed-in accounts without the view role) fall back to the public
  // summary view when that mode is enabled.
  try {
    await loadSession();
  } catch (error) {
    session = null;
    sessionState = "anonymous";
    message(error.message);
    applySessionState();
    if (publicReadOnlyFlagEnabled()) await enterPublicReadOnlyView();
    return;
  }
  applySessionState();
  if (sessionState === "view-only" || sessionState === "operator") {
    showProtectedUi(true);
    byId("workspace").classList.remove("read-only");
    // A valid session supersedes the public read-only notice even when
    // the public flag is enabled server-side.
    byId("read-only-note").hidden = true;
    await refreshAfterSession();
    return;
  }
  if (sessionState === "denied") {
    // Keep the friendly no-view state with its sign-out affordance visible;
    // the public summary view is for anonymous visitors.
    return;
  }
  if (publicReadOnlyFlagEnabled()) {
    await enterPublicReadOnlyView();
  } else {
    message("Sign in with the administrator identity provider to use the Benchmark Lab.");
  }
}

byId("signout-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (!session) return;
  const csrf = byId("csrf-signout").value;
  let response;
  try {
    response = await fetch("/admin/auth/logout", {
      method: "POST",
      headers: { "X-Llama-Catalog-CSRF": csrf },
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
    });
  } catch {
    message("Sign-out failed. Your session may still be active; try again or close the page.");
    return;
  }
  // 204 is the confirmed logout; 401 means the session was already gone
  // server-side, which is equally a confirmed signed-out state.
  if (response.status !== 204 && response.status !== 401) {
    message(`Sign-out failed (${response.status}). Your session may still be active.`);
    return;
  }
  authGeneration += 1;
  session = null;
  sessionState = "anonymous";
  clearRenderedState();
  applySessionState();
  message("Signed out.");
});

// Reads, validates, and attaches the retrieval workload controls to the job
// payload. Each check throws in declaration order before any control is
// attached, so an invalid control never produces a partial payload.
function applyRetrievalSettings(body) {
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
  const generation = authGeneration;
  try {
    const mode = byId("workload-mode").value || "standard";
    if (mode === "stress" && !byId("stress-acknowledgement").checked) {
      throw new Error("Stress mode requires the separate 16-request acknowledgement.");
    }
    // The proxy exposes no reliable runtime vision-capability signal, so the
    // operator must acknowledge the unknown explicitly before the run starts.
    if (mode === "vision" && !byId("vision-acknowledgement").checked) {
      throw new Error("Vision mode requires acknowledgement that vision capability is unknown.");
    }
    const body = buildRunRequestPayload(backendID, modelID, mode);
    const job = await adminBenchmarkRequest("/jobs", body);
    if (generation !== authGeneration) return;
    currentJob = job.id;
    byId("consent").checked = false;
    message("Run accepted. Readiness is checked before any inference request.");
    // The write is accepted; a failed status read re-enters the bounded
    // read-retry policy instead of surfacing a hard error.
    await refreshJobAfterMutation();
  } catch (error) {
    handleRunSubmitFailure(error, generation);
  }
});

// buildRunRequestPayload assembles the job-start body from the form controls.
// Retrieval controls are attached only in retrieval mode. The unknown-capability
// acknowledgement is carried only in vision mode; the server rejects it
// anywhere else, so other modes report it false. Vision mode never streams.
function buildRunRequestPayload(backendID, modelID, mode) {
  const vision = mode === "vision";
  const body = {
    backend: backendID, model: modelID,
    repetitions: Number(byId("repetitions").value), max_output_tokens: Number(byId("max-output").value),
    temperature: Number(byId("temperature").value), top_p: Number(byId("top-p").value),
    time_budget_seconds: Number(byId("time-budget").value), token_budget: Number(byId("token-budget").value),
    cache_state: byId("cache-state").value, workload_mode: mode, allow_interference: true,
    allow_stress_workload: mode === "stress" && byId("stress-acknowledgement").checked,
    allow_unknown_vision_capability: vision && byId("vision-acknowledgement").checked,
    streaming: vision ? false : byId("streaming").checked,
  };
  if (mode === "retrieval") applyRetrievalSettings(body);
  if (mode === "standard" && byId("tool-choice").value) {
    body.tool_choice = byId("tool-choice").value;
  }
  return body;
}

// handleRunSubmitFailure restores the start button and surfaces the failure.
// A request that the server may have accepted reports the unknown-outcome
// suffix instead of implying a clean retry.
function handleRunSubmitFailure(error, generation) {
  if (generation !== authGeneration) return;
  syncStartAvailability();
  message(error.sent
    ? `${error.message} The outcome may be unknown; refresh job status before considering a retry.`
    : error.message);
}

byId("cancel").addEventListener("click", async () => {
  if (!currentJob) return;
  const generation = authGeneration;
  try {
    await adminBenchmarkRequest(`/jobs/${encodeURIComponent(currentJob)}/cancel`);
    if (generation !== authGeneration) return;
    message("Cancellation requested. A partial report may be saved.");
    // The cancel is accepted; a failed status read re-enters the bounded
    // read-retry policy instead of surfacing a hard error.
    await refreshJobAfterMutation();
  } catch (error) {
    if (generation !== authGeneration) return;
    message(error.sent
      ? `${error.message} The outcome may be unknown; refresh job status before retrying.`
      : error.message);
  }
});

byId("refresh").addEventListener("click", () => refreshRuns().catch(handleSessionExpiry));
byId("refresh-job").addEventListener("click", () => {
  transientFailures = 0;
  refreshJob().catch(handleSessionExpiry);
});
byId("message-dismiss").addEventListener("click", dismissNotice);

async function runComparison() {
  if (!baseline || !candidate) return;
  const generation = authGeneration;
  try {
    const report = await compareRequest({ baseline, candidate });
    if (generation !== authGeneration) return;
    displayComparison(report);
    message("");
  } catch (error) {
    if (generation !== authGeneration) return;
    message(error.message);
  }
}

byId("compare").addEventListener("click", runComparison);
byId("export-selected").addEventListener("click", async () => {
  try {
    await exportSelectedRuns();
    message("CSV export downloaded.");
  } catch (error) {
    message(error.message);
  }
});

if (!window.isSecureContext) {
  byId("security-warning").hidden = false;
  byId("signin-link").addEventListener("click", (event) => {
    event.preventDefault();
    message("Sign-in is unavailable over an insecure connection. Use HTTPS through your trusted reverse proxy, or loopback access.");
  });
} else {
  await initialize();
}
