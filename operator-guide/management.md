# Model configuration and administrator access

[Operator guide](../OPERATOR-GUIDE.md)

- [Read and preview settings](#experimental-local-configuration-read-and-preview)
- [Save a proposal](#experimental-durable-proposals)
- [Review a new model entry](#experimental-new-entry-review)
- [Inspect backups and recover uncertain writes](#experimental-backup-recovery)
- [Apply and roll back reviewed changes](#experimental-reviewed-apply-and-rollback)
- [Set up the administrator UI](#experimental-administrator-web-ui)

## Experimental local configuration read and preview

The default-off management listener is independent of federation and diagnostics. Configure a
separate HTTPS address, certificate, and randomly generated preview token in protected runtime
configuration:

```yaml
management:
  listen: "127.0.0.1:9294"
  tls_cert_file: /config/management-cert.pem
  tls_key_file: /config/management-key.pem
  preview_token: "<unique-random-token-at-least-32-characters>"
  targets:
    local:
      directory: /llama-swap-config
      filename: config.yaml
```

For read-only use, mount the llama-swap configuration **directory** read-only at the configured path;
the proxy process needs read permission. File access is currently supported only on Linux. Target IDs are configured
aliases, not client-supplied paths; filenames cannot be paths or symlinks. Use a token distinct from
diagnostics, peer, and configured backend credentials, and use a certificate trusted by clients.
Protect access to the listener and never send the token over plaintext.

Both endpoints use `Authorization: Bearer <token>` and `Content-Type: application/json`. To read
explicitly configured settings, send `POST /management/v1/settings`:

```json
{"target_id":"local","model_id":"example"}
```

The response contains the target and model IDs, the source SHA-256 revision, and a `settings`
object with only flags explicitly present in the command. Numbers and booleans are JSON values;
absent settings are omitted, not inferred from defaults. These are configuration values, not
evidence of effective runtime settings.

To preview changes, send `POST /management/v1/preview`:

```json
{"target_id":"local","model_id":"example","settings":{"context_size":4096,"fit":true}}
```

Supported typed settings are `context_size`, `fit`, `fit_context`, `fit_target`, `cache_ram`,
`batch`, `ubatch`, `parallel`, `flash_attn`, `cache_type_k`, `cache_type_v`, and `gpu_offload`.
The catalog validates batch/ubatch to 1..4096 (a catalog policy bound, not an upstream guarantee),
parallel to -1 (auto) or a positive value, and GPU offload to `auto`, `all`, or an integer at least
-1. Flash attention accepts `on`, `off`, or `auto`; KV cache types accept `f32`, `f16`, `bf16`,
`q8_0`, `q4_0`, `q4_1`, `iq4_nl`, `q5_0`, or `q5_1`. Symbolic GPU values remain symbolic.

Each requested flag must already exist in a recognized, single-line direct `llama-server` command;
block scalars, unknown arguments, shell syntax, and other ambiguous forms are rejected. A matching
per-model `LLAMA_ARG_*` environment override rejects the edit rather than guessing precedence;
unrelated environment entries are preserved. Values sourced from macros are not directly editable.
The response contains only target/model IDs, a SHA-256 source revision, before/after setting values,
and `validation: "yaml_syntax_and_supported_command_only"`. It does not expose the configuration or
command, execute llama-swap validation, verify runtime settings, save a proposal, or write a file.
Neither endpoint replaces the file. These are requested configuration values, not evidence of
effective runtime settings. Absolute GGUF model paths may be single-quoted when they use supported
path characters.

### Experimental durable proposals

Proposal storage is separately opt-in and does not permit configuration writes. Add this to the
`management` section to enable it:

```yaml
proposal_store:
  directory: /proposal-state
  token: "<unique-proposal-token-at-least-32-characters>"
```

Mount a dedicated persistent directory at that path. It must already exist, be owned by the proxy's
effective user, have no group or world permissions (for example `0700`), and be separate from all
configured target and backup directories. This feature currently supports Linux only. The store must not be
modified by unrelated processes; its advisory locking coordinates only cooperating proxy instances.
The proposal token must differ from the preview, diagnostics, peer, and backend credentials. The
preview credential cannot create, list, or delete proposals, and the proposal credential does not
grant access to the settings or preview endpoints.

Using the proposal token, `POST /management/v1/proposals` accepts the same target, model, and
settings as preview plus its `revision`:

```json
{"target_id":"local","model_id":"example","revision":"<preview-revision>","settings":{"context_size":4096}}
```

The source observed during creation must match that revision or the request returns 409. The saved record binds
the target alias and configured directory/filename fingerprint, model, requested settings, source
revision, and redacted changes; it contains no source or candidate configuration. `GET
/management/v1/proposals` lists IDs, `GET /management/v1/proposals/{id}` retrieves one, and `DELETE
/management/v1/proposals/{id}` explicitly deletes it. Proposals remain across restarts until deleted.
The store holds at most 256 records; when full, it rejects new proposals rather than evicting any.
Store errors are reported explicitly; after a failed or interrupted write, list records before
retrying because the outcome may be uncertain. A malformed record can be deleted by its listed ID.

A saved proposal is not permission to apply or proof of effective runtime settings.
`POST /management/v1/proposals/{id}/verify` (with the proposal
token and no request body) rechecks its configured target, source revision, and reviewed changes.
It returns `status: "matched_when_checked"` or 409 when the target, revision, or review no longer
matches. This is a point-in-time check, not an apply authorization or guarantee: external writers
are not locked and may change the source immediately afterward.

Proposal creation, retrieval, deletion, and verification never replace the target file.

### Experimental new-entry review

With Linux ingestion and a proposal store configured, use the **preview token** to send
`POST /management/v1/creation/preview` with a successful, durable ingestion record:

```json
{"target_id":"local","model_id":"new-model","artifact_record_id":"<ingestion-record-id>","executable":"llama-server","settings":{"context_size":4096},"gpu_layers":20}
```

Alternatively, replace `executable`, `settings`, and `gpu_layers` with
`"template_id":"existing-model"` to copy a restricted supported command and device environment
from an existing entry. Explicit mode may also supply `device_environment` as an array of
supported device visibility assignments. Unsupported options, template fields, and environments
are rejected, rather than silently discarded. No performance settings are supplied implicitly.
Only a nonempty block-style `models` mapping is supported. The proxy derives the model path from
the configured ingestion directory and record; the operator must mount the same path for the
backend and arrange access. A matching path does not prove matching mounts or access.

The response contains a redacted `preview`, an `artifact` observation, and a `review_revision`.
Inspect the requested source and command options before using the **proposal token** to send the
same request to `POST /management/v1/proposals/creation`, adding the three values returned above:

```json
{"target_id":"local","model_id":"new-model","artifact_record_id":"<ingestion-record-id>","executable":"llama-server","settings":{"context_size":4096},"gpu_layers":20,"revision":"<preview.revision>","artifact_revision":"<artifact.revision>","review_revision":"<review_revision>"}
```

The server recomputes the review; changed inputs, configured target binding, configuration or
artifact evidence return 409.
The review revision is a change detector, not proof that a person reviewed it. An artifact
observation is not proof of integrity, correspondence to the original download, backend access,
or loadability. The private proposal stores the explicitly selected executable path; responses do
not expose it or the generated command. Proposal-store errors may leave an uncertain creation
outcome; inspect the store before retrying.

The protected apply route below uses the **write token** and all acknowledgements. It rechecks the
proposal, target, and recorded artifact, and creates a backup before replacing the target. Advisory
locks coordinate cooperating processes only; the exclusive edit window must exclude other writers,
including writers to the model directory. Apply does not establish catalog exposure or model state.

After applying and allowing the backend to reload, the **proposal token** can request a separate
catalog check with `POST /management/v1/proposals/{id}/catalog`:

```json
{"backend_id":"local"}
```

The proxy derives the public ID from the selected configured backend's prefix and the proposal's
model ID, then checks the normal aggregated catalog, including peers. This explicitly requested
check may refresh backend `/v1/models` catalogs and, where configured, Ollama `/api/show`
enrichment. It uses configured backend credentials, not the management credential; backend
behavior outside the proxy's control may vary. The proxy does not request a model load, inference,
or benchmark. A default catalog failure returns an error, not an absent result.

`catalog` is `listed_when_checked` or `not_listed_when_checked` in the proxy response at
`observed_at`. Normal catalog caching, stale fallback, optional backend failures, earlier
client-supplied backend credentials, and duplicate public IDs can affect that response. Both
`upstream_freshness` and `selected_backend_relation` are `unknown`: choosing a backend does not
prove that it serves the management target or owns the matching ID. This check also does not prove
the proposal was applied or the backend reloaded. Loadability, loaded state, and effective settings
are reported as unknown.

### Experimental backup recovery

Backup recovery is separately opt-in. Add this to `management`:

```yaml
backup_store:
  directory: /backup-state
  token: "<unique-backup-token-at-least-32-characters>"
  max_backups: 8
```

The limit must be explicitly set from 1 to 32. The dedicated persistent directory must already
exist, be owned by the proxy's effective user, and have no group or world permissions. Keep it
separate from proposal and target directories, including bind-mount aliases that path checks may
not detect. Do not let unrelated processes change the store or its parent paths. Records are
unencrypted owner-only files and may contain secrets; protect the backing storage accordingly.
This feature currently supports Linux only. Recovery endpoints do not create backups; the configured
limit governs managed writes.

The backup token must differ from preview, proposal, diagnostics, peer, and backend credentials. It
grants metadata access and **irreversible deletion of backups**, not
permission to apply or roll back configuration. `GET /management/v1/backups` returns IDs and
metadata for valid records; an unreadable or malformed record is marked `unreadable_or_invalid`
without returning its contents. `GET /management/v1/backups/{id}` returns metadata for a valid
record. `DELETE /management/v1/backups/{id}` explicitly removes that record, including an
unreadable record or a symlink entry, without following a symlink. No endpoint returns backup
contents. A valid record does not prove that a rollback is currently possible.

The list accepts up to 33 entries, including a possible extra record after an interrupted write.
Unexpected filenames, more entries, or unsafe directories fail closed. An operator must inspect and
recover those cases directly in the protected store; never expose or copy its sensitive contents
to logs. After an unsuccessful deletion, the outcome may be uncertain: list or inspect the store
before retrying. Backup recovery operations never modify the target configuration.

### Experimental reviewed apply and rollback

Writes are disabled unless both stores above and a fourth, distinct credential are configured in
`management`:

```yaml
write_token: "<unique-write-token-at-least-32-characters>"
```

The write token must differ from the preview, proposal, backup, diagnostics, peer, and backend
credentials. It authorizes apply and rollback, but not proposal or backup management. Grant it only
to trusted operators. Mount the target **directory** read-write for managed writes; a read-only
mount continues to prevent them. Proposal and backup stores must remain private, persistent, and
separate from each other and all targets. The proxy does not start, stop, or reload a model itself.
However, replacing a configuration watched by llama-swap can reload it and stop running models,
interrupting inference.

Review the proposal before using the write token to send
`POST /management/v1/proposals/{id}/apply`. Review backup metadata before using
`POST /management/v1/backups/{id}/rollback`. Each request requires `Content-Type: application/json`
and all three explicit acknowledgements:

```json
{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}
```

The exclusive edit window means other writers must be paused or take the same exclusive advisory
`flock` on the target directory through replacement. The proxy cannot enforce this for
uncooperative writers. Acknowledgements are operator assertions, not proof that review or exclusion
occurred. Apply rechecks the saved proposal, target binding, current source revision and reviewed
changes while holding the relevant locks. Rollback requires the current content to match the
backup's recorded written revision. No-op and stale operations are rejected.

Before each replacement the proxy durably saves the current content in the protected backup store.
It stages and atomically renames a same-directory file, preserving the target's owner, group, mode,
and accessible extended attributes where supported. Symlinks, hard links, special permission bits,
unsafe metadata, and unsafe stores are rejected. Attribute visibility and writability depend on the
filesystem and OS. After a durable replacement, the oldest backup is rotated if the configured limit
was reached. Rollback also creates a backup of the version it replaces; this can permit a later
reverse rollback while its revision precondition holds.

Successful requests return `status: "written"`, `durability: "confirmed"`, a `backup_id` and
`candidate_revision`. They report `observed: "unknown"` and `effective: "unknown"`: local YAML and
supported-command checks are not llama-swap validation or proof that settings became effective.
A 409 indicates a stale, mismatched, or unchanged request. Other failures may return a JSON result
with `status: "not_written"`, `"written"`, or `"unknown"` and an error code. A known replacement
with uncertain directory sync reports `"written"` and `"uncertain"` durability. A rename error
reports `"unknown"` because some filesystems cannot prove whether it took effect. Backup rotation
can fail after a confirmed write; this returns an error rather than claiming the operation fully
succeeded. Backups are retained on uncertain outcomes, possibly exceeding the limit and requiring
explicit recovery before another write.

In an isolated test of llama-swap revision `85cbb9b`, a running fake model retained its original
startup argument after an apply with config watching disabled. With `-watch-config` enabled, apply
and rollback stopped the running fake process; a subsequent model request started a new process
with the updated argument. The model remained visible in the catalog while no process was running.
This does not verify actual llama-server settings or guarantee reload on other versions or filesystems.
That revision's optional watcher polls file modification time and size, so a write alone does not
guarantee that a change is detected.

The opt-in integration test requires Linux, Go, `unshare`, `ip`, permission to create user and
network namespaces, and a clean local llama-swap binary built from revision
`85cbb9b59ba71d7cbd5c73b3a9e345118f0cb217`. It starts the reference binary and a fake model only
inside a private network namespace:

```sh
LLAMA_SWAP_TEST_BINARY=/absolute/path/to/llama-swap go test ./internal/proxy -run '^TestLlamaSwapReloadWithManagedWrite$' -count=1
```

Do not blindly retry after an error, timeout, lost response, or process interruption: inspect the
target revision and backup metadata in the protected environment first. `backup_id` on an error
identifies an attempted backup whose existence or durability may itself be uncertain. A failed
temporary-file cleanup requires inspecting the target directory; a temporary file can contain
sensitive configuration. The API does not provide exactly-once execution or prove that llama-swap
accepted or loaded the written file.

Starting or changing the listener address requires a restart. Target policy, token, and TLS files
reload with the proxy configuration; removing `management` disables access unless ingestion is
enabled, in which case a restart is required. An invalid reload keeps the previous policy. The client
listener reserves `/management` when management was enabled at startup; the diagnostics API remains
read-only.

## Experimental administrator web UI

The optional administrator UI is available at `/admin/` when `management_ui` is configured. It
authenticates each local user through an OIDC provider. The `view` role sees the catalog, peer receipt
summary, bounded request aggregates, and recent request activity. The activity panel is manually
refreshed from in-memory `request_history`; it is not a process-log viewer. Users with
`administer_federation` can create/join invitations, revoke paired identities, and approve/revoke
target-scoped settings grants. They also see two additional panels on the same admin origin,
separate from the token-gated machine-to-machine management listener routes documented below and in
the federation guide:

- A read-only onboarding readiness panel backed by
  `GET /admin/api/v1/federation/onboarding/discovery` and
  `GET /admin/api/v1/federation/onboarding/plan/{nodeID}`. Discovery candidates are explicitly
  untrusted mDNS hints; the panel never pairs, grants, or enrolls. CA/CSR issuance, private-key
  protection, CRL publication, and service restarts remain manual operator-PKI steps. See
  [onboarding readiness](federation.md#onboarding-readiness-panel).
- An owner review panel backed by `GET /admin/api/v1/management/owner/proposals`,
  `POST /admin/api/v1/management/owner/proposals/cleanup`, and
  `GET|POST /admin/api/v1/management/owner/operations/{proposalID}/{operationID}[/review]`.
  Review of an unknown delegated-operation outcome records only that review; the outcome stays
  unknown and no retry is enabled. See [remote settings delegation](federation.md#remote-settings-delegation).

All panel mutations use the same per-session CSRF token and same-origin enforcement as the other
admin BFF actions; GET inspection routes require only the authenticated `administer_federation`
session. No secrets, tokens, or credential values are returned by these panel APIs. Pairing changes
only identity membership; it does not grant operation scopes. Owner settings grants support two
explicit higher-risk opt-ins — the all-model `model_ids:["*"]` scope and until-revoked (no-expiry)
grants — each requiring its own checkbox confirmation on top of the normal grant confirmation, and
each remaining bound to the same requester/backend/target tuple. Finite expiries remain the
recommended default; see [remote settings delegation](federation.md#remote-settings-delegation) for
the full boundary and the both-nodes-compatible-version requirement. No general YAML editor or
remote shell is available.

Register a confidential OIDC client with authorization-code flow and PKCE S256. Its exact callback URI
must match `redirect_url`:

```yaml
management_ui:
  issuer_url: "https://identity.example/"
  client_id: "catalog-proxy"
  client_secret: "<secret-from-protected-runtime-config>"
  redirect_url: "https://catalog.example/admin/auth/callback"
  groups_claim: groups
  role_groups:
    view: ["catalog-viewers"]
    # Optional: grants benchmark job start/cancel through the OIDC BFF.
    operate: ["benchmark-operators"]
    administer_federation: ["federation-admins"]
    configure_models: ["model-configurators"]
```

`issuer_url` must use HTTPS; `redirect_url` must use HTTPS, or HTTP only when `allow_http_origin` is
explicitly enabled. Store `client_secret` in protected runtime
configuration, keep it distinct from all machine credentials, and do not commit it. Map only groups
that should have local UI access. Supported local roles are `view`, `operate`, `configure_models`, and
`administer_federation`. The latter enables local pairing and grant administration but does not grant
peer operation scopes. `configure_models` authorizes same-origin typed BFF proposal/recovery/apply and
operation-status APIs; every remote mutation still requires an owner grant. The admin page exposes
typed settings only, never raw YAML. Its explicitly invoked macro metadata panel calls
`POST /admin/api/v1/management/settings/macros` under the same `configure_models` session and CSRF
boundary and records `settings.macro.read` audit events. It reports declaration names, scope,
scalar type, per-scope declaration index, effective order, global overrides, self/forward-reference
hints, and path-only use sites for shared root configuration plus the selected model. It reports
recognized references to declared/reserved macros and environment variable names, but never macro
values, raw YAML, raw mapping keys, or resolved environment values. It is not an all-model impact
analysis and does not claim effective runtime behavior. The `operate` role authorizes
exactly two benchmark job actions through the same-origin admin BFF:
`POST /admin/api/v1/benchmark/jobs` (start) and
`POST /admin/api/v1/benchmark/jobs/{id}/cancel` (cancel). Each requires an authenticated OIDC
session holding `operate`, a valid per-session CSRF token, and same-origin enforcement; the proxy
injects the benchmark bearer server-side, so in these mutation requests the token never appears in
browser-visible request or response data, and every other BFF subpath is a 404. Benchmark catalog
discovery, job status, saved history, report inspection, and comparisons remain on the token-gated
`/benchmark/v1` API and do not go through the BFF. Role and CSRF denials are audited when an audit
store is configured; successful starts and cancellations are not audited, so job status and the
report directory remain the record of outcome. If `management_ui` is unconfigured or no group maps
to `operate`, these actions fail closed. See [benchmarks](benchmarks.md#experimental-benchmark-web-ui)
for the full boundary. The default OIDC scopes are
`openid profile email`; configure `groups_claim` when the provider uses a different claim name.

The default session lifetime is eight hours absolute and 30 minutes idle; configured absolute lifetime
must be 5 minutes to 24 hours and idle lifetime must be at least one minute and no greater than the
absolute lifetime. Sessions and login transactions are bounded and held only in process memory, so a
restart clears them. By default the session cookie is Secure, HttpOnly, SameSite=Lax, and
session-bound. The HTTP opt-in below removes the Secure attribute. Changing `management_ui`
authentication settings requires a restart. Provider failure returns an error rather than allowing
anonymous access.

By default the administrator UI must be served over HTTPS. For a trusted-network deployment without
TLS termination, `management_ui.allow_http_origin: true` opts plaintext same-origin requests into the
admin UI's ingestion, creation, and catalog workflows, allows an HTTP `redirect_url`, and issues the
session and login cookies without the Secure attribute. Configure `redirect_url` to match the
browser-facing admin origin and register that exact callback URI with the OIDC provider:

```yaml
management_ui:
  issuer_url: "https://identity.example/"
  client_id: "catalog-proxy"
  client_secret: "<secret-from-protected-runtime-config>"
  redirect_url: "http://catalog.example/admin/auth/callback"
  allow_http_origin: true
  role_groups:
    view: ["catalog-viewers"]
```

The OIDC `issuer_url` stays HTTPS-only in both modes, so the token exchange never travels over
plaintext HTTP. Plaintext mode exposes the OIDC callback parameters, session cookie, and CSRF token
to anyone on the network path; it is only suitable for trusted networks, and HTTPS remains the
recommended deployment. Machine-management APIs and peer routes stay HTTPS-only and keep their
separate bearer credentials regardless of this setting.

The application enforces the session and role checks itself; it does not trust forwarded-user headers.
Serve `/admin/` over a trusted HTTPS origin unless `allow_http_origin` is explicitly set, and
restrict direct access to the plain-HTTP listener to trusted networks. Reverse-proxy authentication
alone does not protect a directly reachable listener. Existing machine APIs continue to use their
separate bearer credentials; those credentials must not be copied into browser code or storage.
