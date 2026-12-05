# GGUF ingestion

[Operator guide](../OPERATOR-GUIDE.md)

- [Configure the Linux ingestion API](#experimental-local-gguf-downloads)
- [Download, adopt, or replace an artifact](#download-adopt-or-replace-an-artifact)
- [Check job results and recover interrupted jobs](#check-job-results-and-recover)
- [Use the administrator panel to ingest and register](#administrator-panel-ingestion-and-registration)

## Experimental local GGUF downloads

On Linux, optionally add this section under `management` to enable the HTTPS ingestion API:

```yaml
  ingestion:
    directory: /models
    record_directory: /ingestion-records
    max_records: 100
    token: "<unique-random-ingestion-token-at-least-32-characters>"
    # huggingface_token: "<optional-distinct-hugging-face-read-token>"
    max_bytes: 107374182400
    max_directory_bytes: 1099511627776
    min_free_bytes: 107374182400
    timeout: 4h
    file_mode: "0640"
```

Mount an existing, proxy-user-owned model directory read-write. It must not be a symlink or
group/world writable, and must be separate from management targets/stores and benchmark reports,
including resolved symlink aliases. Exclude uncooperative writers while ingestion runs. The backend
needs directory traversal and file read access; choose `"0600"` or `"0640"` and configure ownership
and group access accordingly. `max_bytes` limits each artifact. The required positive
`max_directory_bytes` limits the sum of logical regular-file sizes in the model directory and its
subdirectories, including hidden files and the staged download. Hard links are counted once per
directory entry; symlinks are not followed. Nested filesystems, unreadable entries, excessive depth
(over 64), or more than 100,000 entries cause the job to fail closed. Replacement must fit the old
and staged files simultaneously. This is not a filesystem quota: metadata, allocated blocks,
external hard links and outside writers are not controlled. The required positive `min_free_bytes`
reserves filesystem space available to the proxy user, checked before and during staging and
after synchronization. Existing ingestion configurations must add both settings before restart.
Other processes can consume space between checks, and
neither setting deletes files or replaces filesystem quotas and monitoring. Adoption is read-only
and does not enforce these download limits. Credentials belong in protected runtime configuration,
must be distinct from other configured credentials, and must never be placed in URLs or request
bodies.

Mount a separate existing persistent `record_directory` read-write. It must be owned by the proxy
user, private (mode `0700`), and separate from the model directory, management targets/stores, and
benchmark reports, including symlink aliases. Only one proxy process can own it at a time. The
filesystem must support atomic rename without replacement and file/directory synchronization.
`max_records` must be between 1 and 256.

### Download, adopt, or replace an artifact

Use the ingestion token as `Authorization: Bearer <token>` on the management HTTPS listener.
`POST /management/v1/ingestion/jobs` requires JSON, an explicit existing-file policy, and the
corresponding authorization. To download only when the destination does not exist:

```json
{"source":{"repository":"owner/repo","filename":"model.gguf","revision":"main"},"allow_download":true,"existing_file":"reject"}
```

Alternatively, `source` can supply a supported Hugging Face `url` and, when needed, `revision`.
Only single files and single-component revisions are supported; nested and split artifacts are
rejected. Branches and tags may change and are not resolved commit evidence. At most one job runs
at a time. Use `GET /management/v1/ingestion/jobs/current` or
`GET /management/v1/ingestion/jobs/{id}` for status, and an empty-body
`POST /management/v1/ingestion/jobs/{id}/cancel` to request cancellation. Browser origins, when
present, must match the HTTPS management origin; query strings are not accepted.

To adopt an existing file without downloading or changing it:

```json
{"source":{"filename":"model.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true}
```

Adoption accepts only a safe, owned, single-link regular file in the configured directory. It
reads the entire file to calculate SHA-256, applies the per-file size and job timeout, and performs
bounded GGUF metadata inspection. Its record reports `source.kind: "local"`,
`publication: "existing"`, and `durability: "not_applicable"`; it does not assert that the file
came from Hugging Face or that its hash or integrity was verified. The file can then be used in the
reviewed new-entry workflow. Exclude uncooperative writers while it is inspected.

To explicitly replace an existing file with a downloaded artifact:

```json
{"source":{"repository":"owner/repo","filename":"model.gguf","revision":"main"},"allow_download":true,"existing_file":"replace","allow_replacement":true,"acknowledge_exclusive_window":true}
```

Replacement requires an existing safe, owned, single-link regular file. It stages and inspects a
complete new artifact, rechecks the old file, and atomically replaces it; it does **not** create a
backup of the old artifact. A running backend may retain the old inode or behave differently; the
proxy cannot establish whether the model is loaded or stop outside writers. The exclusive window
must exclude uncooperative writers for the entire job. Both old and staged files occupy disk
space until replacement. Missing destinations are not silently treated as new downloads.

### Check job results and recover

While a job runs, its publication state is unknown; after completion, inspect `publication`,
`durability`, and `error_codes` before retrying, especially for unknown publication or cleanup
failure. `not_published` describes the job, not proof that no existing file is present. The
current-job endpoint retains only the latest job in memory. Durable records are available through
`GET /management/v1/ingestion/records` and `GET /management/v1/ingestion/records/{id}`; they
contain the requested source and inspection result at that time, not evidence that the file remains
unchanged or is configured or loaded.

An unfinished record becomes `interrupted` on restart with publication still `unknown`. A job with
an unknown publication, uncertain durability, failed cleanup, or an error after publication also
requires review. New jobs are blocked until each such record has been inspected and acknowledged:
send `POST /management/v1/ingestion/records/{id}/acknowledge` with JSON
`{"acknowledge_uncertain_outcome":true}`. Acknowledgment records operator review; it does not verify
the artifact or resolve the unknown outcome. Inspect the model directory and any private
`.ingest-*.partial` files manually before acknowledging or retrying. A record-write failure after
publication is reported separately and blocks new jobs; restart and inspect the recovered record
and filesystem before acknowledgment. A crash during a record write may leave a private
`.record-*.tmp` file; the record store refuses startup until an operator examines and resolves the
unexpected file. Do not blindly delete it or assume it proves publication.

At the configured limit, the oldest completed record that needs no review or has been acknowledged
is automatically removed when a new job starts. Unacknowledged records block new jobs and are never
evicted. Acknowledged interrupted records are not automatically removed; if they fill the store, an operator must manage retention
offline after stopping the proxy. The store never deletes model artifacts. Ingestion does not
automatically register, load, or run models.

Downloads use HTTPS and a conservative allowlist of Hugging Face redirect hosts, not proxy
environment variables or native Xet reconstruction. Unsupported hosts, redirects, encoded or
unknown-length responses fail explicitly. SHA-256 is calculated but **not verified** against
trusted upstream evidence; bounded GGUF metadata parsing does not prove complete tensor data,
integrity, or loadability. Enabling, disabling, or changing ingestion configuration, including its
credentials and limits, requires a restart; an ordinary configuration reload preserves the current
job.

### Administrator panel ingestion and registration

An operator signed in to the `/admin/` panel with the `configure_models` role can run the same
ingestion and new-entry workflows from the browser. The panel calls in-process same-origin adapters
under `/admin/api/v1/management/ingestion/*` and
`/creation/*`; it does not re-enter the TLS management listener, and management bearer tokens
(preview, proposal, ingestion, backup) are never sent to or stored by the browser. Non-GET actions
require the session CSRF token; GET status reads do not. The adapters mirror the management
listener's exact validation, single-job serialization, and error dispositions. Plaintext same-origin
requests to these adapters are accepted only when the administrator UI's `allow_http_origin`
opt-in is set (see [Administrator UI](management.md#experimental-administrator-web-ui)); the
plain-HTTP ingestion listener and peer routes remain HTTPS-only either way.

From the panel the operator can:

- Start a download job with the explicit `reject` policy (download only when the destination does
  not exist), watch the single current job, or request cancellation. The record list and its
  acknowledge action expose the same review flow as the API.
- Adopt an existing file (the `adopt` policy) with the explicit unverified-source acknowledgement.
  Adoption is read-only: it applies the configured per-file `max_bytes` limit and job timeout,
  computes SHA-256, and inspects GGUF metadata, but skips the directory size-quota and
  free-space-reserve checks that apply to downloads. It does not prove upstream identity, content
  integrity, or loadability.
- Replace an existing file with the replacement acknowledgement and exclusive-window
  acknowledgement. The staged artifact is inspected, the old file rechecked, and the swap is
  atomic, but the **old artifact is not retained** — no backup or quarantine copy is created.
  Both files must fit simultaneously. The exclusive window is operator-enforced: the advisory
  lock only coordinates cooperating ingestion jobs; the operator must exclude arbitrary external
  writers for the entire job.
- Register a model end to end: preview, proposal creation with the returned review revisions,
  read-only verification, apply, and a post-apply catalog check. Apply and rollback each require
  three separate acknowledgements (review, disruption, exclusive window) before execution.
  Verification is a point-in-time recheck, not an apply authorization.
- Roll back a managed write from a backup. Rollback carries the same three acknowledgements and
  does not prove the backend reloaded or that the previous settings are effective.

Uncertain or interrupted records (unknown publication, uncertain durability, failed cleanup, or
crash during record write) block new jobs until the operator inspects and acknowledges each record
from the panel; acknowledgment records the review, it does not resolve the outcome or verify the
artifact. Some record-store failures or stale `.record-*.tmp` files cannot be resolved from the
panel: the record store refuses startup until an operator examines and resolves the unexpected file
offline after stopping the proxy. Do not retry blindly after an error, timeout, or interruption.

**Audit fail-closed:** high-impact mutations (job start, cancellation, record acknowledgment,
proposal creation, apply, rollback) require the local audit store and peer state before execution
and return "audit store unavailable" (`503`) when either is missing or cannot be written, so the
mutation never runs without an audit trail. If audit **completion** fails after a mutation has run,
the response is "audit completion unavailable; outcome unknown" (`503`): inspect the audit event
and the target state before retrying rather than repeating the action.

**Catalog check vs readiness.** The post-apply catalog check is explicitly requested and
point-in-time only: it reports `listed_when_checked` or `not_listed_when_checked` at `observed_at`,
and returns `upstream_freshness`, `selected_backend_relation`, `loadability`, `loaded_state`, and
`effective_settings` each as the literal value `unknown`. When the model is listed,
the panel offers a benchmark link that navigates to `/benchmark/#model=<public-model-id>`; this
only prefills the benchmark UI form. Nothing is inferred or launched by opening the panel, starting
a job, applying a proposal, or following the link. Catalog exposure is not readiness or runtime
activation.
