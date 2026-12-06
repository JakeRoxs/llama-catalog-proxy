# Synthetic benchmarks

[Operator guide](../OPERATOR-GUIDE.md)

- [Run and compare benchmarks from the CLI](#controlled-synthetic-benchmark-runs)
- [Set up the web UI and run standard or retrieval workloads](#experimental-benchmark-web-ui)
- [Review and track A/B variants](#experimental-ab-variant-workflows)

## Controlled synthetic benchmark runs

Build the separate benchmark command:

```console
go build -o ./bin/llama-catalog-proxy-benchmark ./cmd/llama-catalog-proxy-benchmark
```

The runner sends inference requests, so every run requires the explicit
`--allow-active-inference-interference` opt-in. The proxy API does not expose active inference state;
use the flag only when you accept possible interference with other users. The runner never loads or
unloads models, restarts services, changes configuration, or tunes settings. It accepts only a
loopback/private-network IP endpoint, does not follow redirects, runs at concurrency 1, and requires
the requested model to be uniquely observed ready with lifecycle evidence no older than five minutes.
Configure the protected diagnostics API and request history first. Enable both
`request_history: true` and
`request_observation: true` to collect proxy timing observations; missing observations remain
unknown. Supply the dedicated diagnostics key through the environment, not a command-line argument:

```console
export LLAMA_CATALOG_DIAGNOSTICS_URL=http://127.0.0.1:9292
read -rsp 'Diagnostics API key: ' LLAMA_CATALOG_DIAGNOSTICS_API_KEY
echo
export LLAMA_CATALOG_DIAGNOSTICS_API_KEY
./bin/llama-catalog-proxy-benchmark run \
  --backend default \
  --model your-public-model-id \
  --repetitions 2 \
  --time-budget 4m \
  --token-budget 4096 \
  --cache-state unknown \
  --allow-active-inference-interference
```

Each run uses versioned synthetic fixtures for a tool round trip, low/high reasoning controls,
literal `</think>` text, system-prompt defaults, and fenced examples. Limits are three repetitions,
128 output tokens per request, 4,096 reserved output tokens, and five minutes; cancellation saves
a partial report. Reports and comparisons are written under the Git-ignored `benchmark-runs/`
directory with owner-only permissions. They store settings, byte counts, request IDs, bounded
measurements, and correctness outcomes, never request/response bodies or reasoning text.
Comparisons of partial or canceled runs include per-workload recorded and expected sample counts;
missing workloads and observations remain unmeasured rather than being treated as successes.

Compare two saved run IDs with:

```console
./bin/llama-catalog-proxy-benchmark compare \
  --baseline 'bench-<baseline-id>' \
  --candidate 'bench-<candidate-id>'
```

### Experimental benchmark web UI

The optional UI uses the existing HTTP listener at `/benchmark/` and is independently protected
from diagnostics and management. It is disabled unless `benchmark` is configured:

```yaml
diagnostics_api_key: "<distinct-diagnostics-key>"
benchmark:
  token: "<unique-random-benchmark-token-at-least-32-characters>"
  proxy_origin: "http://127.0.0.1:8080"
  report_directory: /benchmark-runs
```

`proxy_origin` must be the configured proxy's loopback or private-IP HTTP(S) origin, reachable
from inside the container. Diagnostics must be enabled and the chosen backend/model must have
fresh, unique readiness evidence; if that evidence is unavailable, the run fails closed. The
proxy origin is fixed by the operator, not selected by the browser. The report directory must
already exist, be owned by the proxy user, have no group/world permissions, and be separate from
management targets and stores. Mount a dedicated persistent directory read-write there. The UI
currently supports Linux only.

**Secure the listener before use.** The proxy listener itself is HTTP: use HTTPS termination at
Traefik or another trusted reverse proxy and restrict direct untrusted access to the HTTP listener
and its network. A browser on localhost may also use loopback directly. Never send tokens over an
untrusted plaintext connection; do not rely on forwarded headers as proof of TLS. The benchmark
token must differ from diagnostics, management, peer, and backend credentials. The UI keeps it
only in page memory, not browser storage or URLs. The UI assets contain no credentials; the API
requires the dedicated bearer token by default. Setting `benchmark.public_read_only: true`
exposes only the saved-run summary listing (`GET /benchmark/v1/runs`) without authentication;
other API reads and direct API job actions require the token. Browser UI start/cancel always use
the OIDC BFF described below and fail closed unless `management_ui` is configured; there is no
token-based UI fallback. Report details, catalog, status, and comparisons still use the benchmark
token. Leave public summaries off unless they are safe to share. Changes to benchmark configuration
or its diagnostics key,
including disablement and token rotation, require a proxy restart.

Opening or unlocking the UI does not start inference. The backend and model selectors are populated
from the proxy's cached catalog; selecting a catalog entry does not mean its model is ready. The
benchmark still requires fresh readiness evidence before inference. Review the limits, explicitly
acknowledge possible interference, and select **Start benchmark**. At most
one job runs per proxy process. Canceling is asynchronous and may produce a partial report. Job
status retains only the latest job in memory and is lost on restart; reports remain in the mounted
directory. A failed or interrupted report write has an unknown outcome and exposes the attempted
run ID for inspection. After a lost response or interruption, inspect current job status and report
history before retrying; execution is not exactly-once. Listing is limited to 100 reports selected
by file modification time and fails explicitly if the directory exceeds 2,048 entries. Run inspection
shows per-sample elapsed time and diagnostic outcomes; unavailable observations remain unknown.

The authenticated API provides `GET /benchmark/v1/catalog` (cached backend IDs and canonical public
model IDs; no readiness guarantee), `POST /benchmark/v1/jobs`, `GET /benchmark/v1/jobs/current`,
`GET /benchmark/v1/jobs/{id}`, `POST /benchmark/v1/jobs/{id}/cancel`,
`GET /benchmark/v1/runs`, `GET /benchmark/v1/runs/{id}`, and
`POST /benchmark/v1/compare`. The job request requires `backend`, `model`, and
`"allow_interference": true`; optional limits remain bounded by the existing runner.
Comparisons preserve missing sample counts and label unsupported evidence. Catalog discovery does
not explicitly load models or change proxy configuration. If model
readiness changes after preflight, an inference request may nevertheless cause backend-side loading.

The browser UI controls benchmark jobs through a separate same-origin OIDC BFF instead of sending
the benchmark bearer for mutations. This requires `management_ui` OIDC to be configured:
`POST /admin/api/v1/benchmark/jobs` (start) and `POST /admin/api/v1/benchmark/jobs/{id}/cancel`
(cancel) require an admin session holding the `operate` role plus a valid CSRF token and
same-origin check. The proxy injects the benchmark bearer server-side into the in-process call; in
these mutation requests the bearer never appears in browser-visible request or response data, and
every other BFF subpath is rejected. Role and CSRF denials are audited when an audit store is
configured; successful starts and cancellations are not audited, so job status and the report
directory remain the record of outcome. Without an admin session or `operate` role these UI actions
fail closed.
Reads are unaffected: catalog discovery, current job status, saved history, report inspection,
and comparisons still use the token-gated `/benchmark/v1` API (or the `public_read_only`
summary listing), and direct API clients keep using the benchmark bearer for all protected
endpoints, including `POST /benchmark/v1/jobs`. Either mutation path requires the same explicit
operator consent:
the operator reviews the workload, acknowledges possible interference, and starts the run.

The UI defaults to the unchanged **Standard** workload suite. **Retrieval** is a separate,
user-selected mode that generates deterministic synthetic archives with a selected corpus style,
seed, approximate 256–32,768-token target derived from character counts, needle position, and
repetition count. It uses a server-enforced 1 MiB serialized request-body ceiling; output-token and
duration budgets still apply. The current proxy has no safe configured tokenizer preflight route, so
the displayed target is approximate and neither actual prompt token count nor context fit is known.
Run details show backend-returned cached-token and engine timing evidence when available and display
missing observations as unknown. Retrieval comparisons reject different workload/settings/cache
evidence rather than presenting mismatched pairs as comparable. Prompts, generated archives, needles,
answers, and response bodies are not persisted.

For direct API clients, send `"workload_mode": "retrieval"` with
`prompt_target_tokens` (256–32,768), `needle_position` (0–1), `corpus_style`
(`repetitive`, `technical`, `code`, or `mixed`), and integer `seed` (0–999,999,999).
Omitting `workload_mode` selects standard mode; retrieval-only fields are rejected in standard mode.

Comparisons keep correctness separate from performance and report repeated-run variation,
incomplete/truncated outcomes, and requested-setting confounders. Proxy timing is retrieved by the
exact returned proxy request ID after each inference request. Model-level aggregate draft acceptance
and approximate shared-device memory are contextual snapshots, not per-request attribution;
per-round acceptance,
active inference state, and applied runtime sampling/draft configuration are unsupported or unknown.
These synthetic checks are regression evidence for the tested behavior, not a general model-quality
score or proof that a configuration is faster.

### Experimental A/B variant workflows

Each A/B workflow configures exactly one variant against one target alias and model ID. An A/B
comparison of two variants is two workflows sharing one optional comparison ID (`abc-` followed by
32 lowercase hex characters); every workflow in a comparison must carry the same target/model
binding, and a new workflow that differs from an existing comparison's binding is rejected. The
journal lives in a private `ab-journal` subdirectory under the benchmark `report_directory` and
fails closed when `benchmark` is not configured, so A/B state is never invented.

Access is through the protected `/admin/` administrator UI (`configure_models` role) or its
same-origin API: `GET /admin/api/v1/management/ab/workflows` lists recorded workflows,
`POST /admin/api/v1/management/ab/workflows` creates one, and per-workflow actions use
`POST /admin/api/v1/management/ab/workflows/{workflow-id}/{action}` with
`propose`, `apply`, `confirm`, `measure`, `restore`, or `cancel`. Non-GET requests require the
session CSRF token. Creation requires a configured management target.

The lifecycle is explicit and manual:

- **Propose** (from `open`) validates a typed diff through the same preview rules as the
  [managed settings API](management.md#experimental-local-configuration-read-and-preview) and is limited to
  the 12 curated settings. The proposal's target/model must match the workflow's persisted
  identity; a cross-target or cross-model proposal is rejected before anything is saved.
- **Apply** (from `proposed`) and **restore** (from `applied`, `confirmed`, or `measured`) each
  require all three acknowledgements — `acknowledge_review`, `acknowledge_disruption`, and
  `acknowledge_exclusive_window` — plus the proposal or backup store configured for managed
  writes. Each opens an audit transaction (`ab.workflow.apply` or `ab.workflow.restore`) and
  records intent and outcome journal snapshots. Other actions are recorded in the journal only;
  audit coverage is limited to apply and restore.
- The recorded apply outcome gates every later action. Only a `written` outcome with a
  durably recorded, valid backup reference reaches `applied` in a state where confirm, measure,
  and restore are legal; the API handler rejects the others with 409 regardless of the client,
  and the UI offers no action. An unknown outcome, or a written outcome whose backup reference
  was not durably recorded, routes to `needs_review` with outcome `unknown` (the written fact is
  preserved in limitations). A known `not_written` outcome stays in `applied` with outcome
  `not_written`: it can only be canceled — confirm, measure, and restore are rejected, and the
  UI offers no action, so inspect the journal record instead.
- Confirm, measure, and restore also re-resolve the backup record before advancing the journal:
  the stored backup must still exist and its target, model, proposal, and source revision must
  exactly match the workflow's persisted binding. The check fails closed — a missing record is
  404, a mismatched binding is 409, and a corrupt or unavailable backup store is 503 — and the
  written outcome is never relabeled; only the attempted action is rejected for inspection.
  Because the UI offers actions from the journal's recorded reference, it can still present an
  action for a record the server no longer resolves; the server then rejects it and the UI
  directs you to inspect before any retry. Restore then selects the target from the workflow
  binding, whose bound target the resolved record must equal.
- **Confirm** (from `applied`) requires `confirm_activation: true`, a written apply outcome, and
  a backup record that still resolves to the workflow's bound backup. It records, per variant,
  only that the operator confirmed the activation. It never verifies effective runtime settings,
  which remain unknown, and one variant's confirmation never carries into the other.
- **Measure** (from `confirmed`) links two distinct, pre-existing run report IDs that must
  already exist in the report directory. Both runs must be for the workflow's bound model and
  agree on backend, workload version, workload mode and retrieval settings, request-shaping
  settings, and cache evidence; the pair must also pass the same comparison validation a normal
  benchmark comparison applies. It also requires a recorded prior operator confirmation and a
  resolvable bound backup record. It does not launch benchmark jobs and does not validate serial
  job ordering; launching a normal benchmark run remains independently authorized through the
  benchmark bearer token and its job flow.
- **Cancel** is available from `open`, `proposed`, `applied`, `confirmed`, and `measured`. For an
  `applied` workflow with a recorded `not_written` outcome, cancel is the only legal
  continuation.

Unknown or uncertain outcomes stop at `needs_review`: an uncertain apply/restore write, a written
outcome without a valid recorded backup reference, a corrupt journal record (including an older
unbound v2 record, since schema v3 requires the target/model binding on every snapshot), a
sequence gap, or an unresolved open intent all surface as `needs_review` with an unknown outcome,
the workflow then offers no actions in either the API or the UI, and there is no automatic resume
or resolve route and no resolve endpoint. Inspect the workflow's journal record read-only and
decide recovery deliberately; nothing is retried automatically.

This is not an automatic sequential A/B runner. Nothing schedules or launches benchmark runs,
waits for their completion, advances phases for you, or proves that a variant was effective at
runtime.
