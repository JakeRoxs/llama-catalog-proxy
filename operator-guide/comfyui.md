# ComfyUI setup

[Operator guide](../OPERATOR-GUIDE.md)

- [Route `/comfyui` through llama-swap](#comfyui-integration)
- [Forward selected requests directly to ComfyUI](#direct-service-routes)
- [Configure GPU admission and release checks](#gpu-admission-and-release)
- [Wait for the ComfyUI queue before forwarding inference](#wait-for-the-queue)

## ComfyUI integration

When the GPU backend is llama-swap, the `/comfyui` example forwards the path unchanged, including
query strings, encoded path segments, backend credentials, and WebSocket upgrades. That optional
llama-swap configuration can define the reserved local model ID `comfyui_auto`; llama-swap then owns
the redirect, cold-start restrictions, path stripping, and ComfyUI compatibility settings.

### Direct service routes

An owner may optionally configure `peer.comfyui_result_read` with the persistent ComfyUI service
origin, separate from the llama-swap backend used by `path_routes: /comfyui`:

```yaml
peer:
  comfyui_result_read:
    url: http://comfyui:8188
    image_upload_max_bytes: 16777216 # optional; default 16 MiB, maximum 64 MiB
    # api_key: keep-owner-credential-in-protected-config
  exposed_path_routes:
    comfyui: /comfyui
```

When enabled, local and authorized peer bodyless `GET` requests for `/comfyui/history`,
`/comfyui/history/<prompt_id>`, and `/comfyui/view` with an output `filename` are served directly by
that owner-configured persistent service. Status reads for `/comfyui/prompt`, `/comfyui/queue`, and
`/comfyui/system_stats` also bypass llama-swap, with no query parameters allowed. Their core `/api`
aliases (for example `/comfyui/api/queue` and `/comfyui/api/history`) are supported, as are
`/comfyui/api/jobs` and `/comfyui/api/jobs/<id>` with bounded, validated listing filters. These handlers
were verified against installed ComfyUI source; there is no core `/health` handler in that snapshot.
System stats indicate server responsiveness and device metrics, not GPU-lease readiness.

The same target serves the UI root (`/comfyui/`, with a redirect from `/comfyui`) and `index.html`
directly when the persistent origin responds to a lightweight queue probe. If the origin is stopped or
unavailable, the root falls back through the scheduler to start the service. The target also serves
`favicon.ico`, `user.css`, `materialdesignicons.min.css`, and supported static file types under
`assets/`, `scripts/`, `extensions/`, `locales/`, `fonts/`, and `templates/` directly. Named GET metadata
routes (`features`, `extensions`, `embeddings`, `models`, `models/<folder>`, `object_info`,
`object_info/<node>`, `users`, `settings`, `settings/<id>`, `workflow_templates`) and core `/api` aliases bypass
llama-swap too. Asset queries accept only bounded `v`/`t` cache keys; metadata queries are disallowed.
The installed `object_info` handler invokes plugin metadata methods, so custom nodes must be trusted;
this is not a guarantee that arbitrary plugin code cannot touch a GPU.

Saved-workflow reads use named GET `userdata`/`v2/userdata` listing routes and `userdata/<file>` for
canonical relative JSON/CSS filenames. Listing queries accept only validated directories and the
installed boolean listing options. Single-encoded nested workflow filenames are preserved for the
upstream router; traversal and double-encoded paths are rejected. These requests use the configured
owner-side backend identity, not an authenticated per-browser identity: incoming `Comfy-User`, cookies,
and authorization are not passed through. Configure any owner `Comfy-User` header in protected backend
headers. This does not implement ComfyUI multi-user account switching or end-user isolation.

Settings saves (`POST /comfyui/settings` and `/settings/<id>`) and their `/api` aliases also route
directly with a 1 MiB JSON-body limit. Whole-settings saves require a JSON object; one-setting saves
accept any valid JSON value. Workflow saves use `POST /comfyui/userdata/<file>` (or its `/api` alias)
with a 4 MiB JSON-body limit, restricted to `workflows/*.json` (including nested folders),
`comfy.templates.json`, and `comfy.keybindings.json`. Nested filenames must be URL-encoded as one route
parameter, such as `workflows%2Fexample.json`; unencoded move paths and traversal are rejected.
Only boolean `overwrite`/`full_info` query options are accepted for file saves. JSON, plain-text JSON,
and missing content types are supported to match the installed frontend; UTF-8 JSON is validated and
forwarded with the correct content type. Saves retain owner identity and peer path authorization,
never fall back to llama-swap, and are not automatically retried after errors. After a timeout,
read back the setting/file to determine its state before retrying; a write may already have completed.

GET `/comfyui/ws` (and `/comfyui/api/ws`) supports a validated WebSocket upgrade and optional bounded
`clientId`. The installed handler negotiates feature flags and reports progress, not generation.
Upgrades retain handshake headers but not caller credentials. Owner-side frontend requests, result
reads, and WebSockets have separate bounded concurrency pools; peer path-service limits still apply.
Unavailable UI requests do not fall back to llama-swap. This is an explicit core-route allowlist,
not a catch-all for custom-node APIs, account changes, arbitrary file writes, deletes, or moves;
full browser compatibility with installed plugins still requires deployment verification.

Input-image `POST /comfyui/upload/image` and `/comfyui/api/upload/image` also bypass llama-swap
automatically when this target is configured; no separate upload enable flag is required. Multipart
bodies are fully size-bounded and validated before forwarding, with no temporary files. They must
contain exactly one image file with a supported image extension/signature and may include `type=input`,
a canonical relative `subfolder`, and `overwrite=true|false|1|0`. Output/temp destinations, unknown or
duplicate fields, traversal filenames, encoded separators, and query parameters are rejected. The
size limit includes multipart overhead. Actual image decoding remains ComfyUI's responsibility.

The proxy rejects unsupported queries and non-output result-file types; caller `Authorization`/cookies
are not forwarded, while only owner-configured backend credentials may be applied. Peer reads and
uploads still require the existing `comfyui` `path_access`
grant. Generation `POST /prompt` (including its `/api` alias), queue mutations, and other
non-allowlisted paths continue through the configured
`/comfyui` llama-swap path route, so result reads neither acquire a GPU lease nor bypass scheduling
for GPU-using operations. Peer requests using ComfyUI `blake3:` filenames are denied until their
multi-user identity behavior is verified; owner-local requests may use them. This setting does not
keep the ComfyUI process/container alive, unload its models, release GPU memory, or verify `/free`.
History remains in-memory and is lost on a real ComfyUI restart; interrupted jobs are not represented
as successfully completed. This setting only provides result routing when the configured persistent
service is already running.

### GPU admission and release

An owner may configure the code-only release verifier with explicit free-VRAM evidence thresholds:

```yaml
peer:
  comfyui_lease:
    release_timeout: 2m
    poll_interval: 500ms
    queue_idle_samples: 2
    minimum_free_vram_bytes:
      "cuda:0": 2147483648
    # Optional: opt these exact local backend IDs into proxy-only admission.
    # Include the backend selected by path_routes: /comfyui.
    admission_backends: [comfyui_scheduler, other_gpu_backend]
```

With `admission_backends` omitted, this remains a code-only release verifier and must only be invoked
after an external scheduler has closed admission. With it configured, eligible requests forwarded
through catalog-proxy use the in-process coordinator: initial `unknown` state is reconciled on the
first eligible request; an accepted ComfyUI prompt activates its lease; and a competing request waits
for queue drain, one `/free` request, and repeated configured VRAM observations before forwarding.
The verifier retries observations, not `/free`. Non-2xx or ambiguous first-prompt outcomes leave the
state unknown. A competing backend load failure is returned normally and does not automatically retry
the request or release operation.

The coordinator applies to requests under the `/comfyui` scheduler path and recognized llama-swap
model-dispatch routes, including model inference endpoints, model-specific GET endpoints such as
`GET /props`, and `/upstream/{model}/...`. ComfyUI scheduler-path requests acquire or reuse the lease;
the UI root is served directly without a model-state transition when its persistent origin is already
available. Recognized model-dispatch requests release the lease before forwarding. Other
traffic, including the llama-swap UI/static files, read-only status APIs, and management/control
endpoints, passes through without lease transitions. Keep the classifier aligned with the deployed
llama-swap model route table: newly added or custom model-loading routes are not automatically gated.
This is a best-effort gate for requests that pass through this proxy. It cannot stop direct llama-swap
clients, operator/management actions, startup preloads, autonomous scheduler activity, or GPU work on
other paths. It does not establish host-wide exclusivity or preserve ComfyUI's process/container.

`admission_backends` is opt-in and requires the `/comfyui` path backend to be listed. Use backend IDs
that actually represent the conflicting workloads in this deployment; configuration cannot prove
that they cover all GPU users. A release failure leaves the coordinator blocked; automatic `/free`
retry is deliberately disabled, and recovery currently requires restarting the proxy and obtaining
fresh evidence. No llama-swap or ComfyUI changes are required or made by this proxy-only mode.

Without runtime admission configured, the verifier may still be invoked explicitly, for example from
a separately approved scheduler stop hook:

```sh
llama-catalog-proxy comfyui-lease release --config /config/config.yaml --acknowledge
```

The verifier requires repeated empty `/queue` samples before `/free`, then repeated empty queue and
per-device `vram_free` threshold samples afterward. HTTP 200 alone never confirms release. Missing or
unsupported device evidence and timeouts return `state: unknown` and a non-zero exit. The standalone
command does not stop ComfyUI or wire itself into llama-swap.

When `admission_backends` is configured, the coordinator is wired into common owner-side backend
dispatch, including authorized peer inference/path forwarding. It starts in `unknown`, verifies release
before competing admission, assigns opaque lease IDs, and drains submitted HTTP requests before invoking the
queue/VRAM verifier. A successful first ComfyUI prompt response activates its lease; ambiguous starts
leave admission unknown. Competing requests reserve the released domain while being forwarded. This
process-local state is reset to unknown on proxy restart or config reload; it is not durable recovery.

With one `admission_backends` entry, startup recovery for model requests automatically checks that
backend's llama-swap `/running` endpoint. The proxy can resume admission without `/free` if two snapshots
show the same sole ready model (other than `comfyui_auto`) and the direct ComfyUI queue stays
empty across the configured samples between them. This is scheduler evidence, not proof of
VRAM ownership or protection against renders submitted outside the scheduler. An inconclusive
response or multiple admission backends falls back to the full release verifier. An active or
ambiguous ComfyUI handoff still requires the normal release checks.

An explicit ComfyUI prompt or the llama-swap UI's `GET /upstream/comfyui_auto/` can acquire the
initial lease without checking free VRAM first. These requests still go to llama-swap so it can
evict a resident model before forwarding to ComfyUI. This does not reopen admission after an
ambiguous `/free` or a failed scheduler handoff. Keep `/comfyui` pointed at the scheduler,
not at the direct ComfyUI origin, for this GPU-sharing setup.

The separate Linux private Unix-socket transport is implemented and tested but is not started by the application
and has no configuration/CLI binding. It requires an existing owner-only directory, creates a
mode-`0600` socket, rejects symlink directories and existing paths, and never binds TCP or peer routes.
The version-1 protocol has GET `/v1/lease/status` and POST `acquire`, `activate`, `release`, and
`invalidate` under `/v1/lease/`. POSTs require `application/json` with `version: 1` and, except for
acquisition, a `lease_id`. Bodies are capped at 2 KiB, mutations at eight concurrent requests, and
operations at a caller-configured bounded timeout. The successful operation's `operation_lease_id`
binds its result/receipt; the separate `lease_id` reports the current snapshot, which may have advanced.

Transport startup and shutdown force `unknown`, discard receipts/lease IDs, preserve outstanding
in-process reservations, and cancel active verification. No startup `/free` or automatic recovery
occurs. POST `/v1/lease/reconcile` returns `501` until the owner binding can establish exclusive
admission; a client-supplied assertion is not sufficient. Unexpected existing sockets are not assumed
stale or removed. Cleanup removes only the same socket inode created by this transport.

This is not a deployment-level lock: it has no durable restart recovery, deployed helper endpoint,
or enforcement over direct llama-swap clients and autonomous loads. Do not treat these tests or the
standalone release CLI as proof of a safe shared-GPU handoff. `admission_backends` enables only the
documented best-effort gate over requests mediated by catalog-proxy; persistent-container lifecycle
management is not implemented.

### Wait for the queue

`comfyui_wait_timeout` optionally prevents recognized inference requests routed to the same backend
endpoint as `/comfyui` from reaching that backend while ComfyUI has queued or running jobs. Requests
routed to other backend endpoints are not delayed. It polls the configured `/comfyui` backend's
`GET /comfyui/queue` and returns HTTP 504 rather than forwarding when the timeout expires. A queue
query failure returns HTTP 502 (fail-closed). The option requires `path_routes: /comfyui` and is
disabled when omitted or set to `0`. It does not delay ComfyUI requests or non-inference requests,
and only coordinates submissions that pass through this proxy; direct ComfyUI submissions are
visible while present in its queue but cannot be tracked during the brief submission/queue update
race. Clients must retry a 504 after the render completes.
