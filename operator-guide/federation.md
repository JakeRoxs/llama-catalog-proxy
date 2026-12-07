# Peer federation

[Operator guide](../OPERATOR-GUIDE.md)

- [Set up static peers](#experimental-peer-federation)
- [Configure operator-CA mTLS](#optional-operator-ca-mutual-tls-identity)
- [Inspect local audit evidence](#local-audit-evidence)
- [Back up and recover](#federation-backup-and-recovery)
- [Renew certificates](#certificate-renewal)
- [Pair peers and grant access](#pairing-and-grants)
- [Review onboarding readiness](#onboarding-readiness-panel)
- [Look up routing and request limits](#peer-routing-and-request-limits)
- [Delegate model settings](#remote-settings-delegation)

## Experimental peer federation

The optional HTTPS peer listener serves `GET /peer/v1/report` and `POST /peer/v1/inference`.
Reports export cached catalog IDs from explicitly selected local backends. The report request itself
does not contact backends; owner-side refresh runs separately. Missing and incomplete evidence
remains unknown or partial. Optional mDNS discovery lists untrusted candidates only; reports are not
forwarded recursively. See the [node-agent contract](../NODE-AGENT-CONTRACT.md) for report semantics.

```yaml
peer:
  node_id: node-a
  listen: "0.0.0.0:9293"
  tls_cert_file: /config/peer-cert.pem
  tls_key_file: /config/peer-key.pem
  local_backends: [default]
  peers:
    node-b:
      token: "<unique-peer-token-at-least-32-characters>"
      catalog_read: true
      diagnostics_read: true
      inference: true
      url: "https://node-b.example:9293"
      outbound_token: "<different-token-issued-by-node-b>"
      ca_file: /config/node-b-ca.pem
      route_inference: true
```

Use a unique, randomly generated token per peer, stored in protected runtime configuration, and
use TLS certificates trusted by the peer. Tokens must be distinct from configured diagnostics and
backend credentials. Peers authenticate with `Authorization: Bearer <token>`; a grant without
`catalog_read: true` cannot read reports. Only declare backends this node owns; a backend URL or
prefix does not establish ownership.
`inference: true` separately grants that peer permission to send inference to explicitly owned
backends. `route_inference: true` separately permits this node to send inference to the peer;
both directions default to false.
`diagnostics_read: true` separately permits that peer to receive backend readiness evidence in
reports; it requires `catalog_read: true` and defaults to false. It does not grant access to the
local diagnostics API or other diagnostic data.

For the current manual onboarding flow, choose stable node IDs first, configure and verify each
node's certificate identity/trust and peer listener reachability, then exchange inbound and outbound
tokens out of band. The local `token` authorizes the remote node's requests to this node; the local
`outbound_token` is sent to the remote node and must match its `token`. Reciprocal links use distinct
tokens for the two directions. Enable only the scopes needed in each direction, configure the
counterpart independently, and pair identities separately; pairing alone does not create grants.
Validate the local file with `--check-config` and inspect a secret-free handoff summary with:

```sh
llama-catalog-proxy peer config plan --config /config/config.yaml
```

The planner reads and validates the existing configuration through the canonical config loader. It
reports configured directions, scope names, and counterpart field names, but does not show URLs,
credentials, or certificate paths, modify configuration, verify the other node's configuration, or
establish trust.

When `peer` is configured, `node_id`, `listen`, `tls_cert_file`, and `tls_key_file` are required;
`local_backends` and `peers` may be empty. `federation_id` opts into mTLS identity membership and
requires the local client CA/CRL files plus protected membership and audit directories. For each
peer grant, `token` is needed for inbound requests and `url` plus `outbound_token` for outbound
requests. Outside federation mTLS, outbound `ca_file` may be omitted only when system TLS roots are
appropriate. Federation mTLS requires both peer `ca_file` and `crl_file`. Every operation scope
defaults off; path service access/routes, owner-management grants, aliases, and backend ownership are
separately configured features.

Optional mDNS/DNS-SD candidate advertisements and browsing require a federation-enabled peer listener
and a selected multicast interface. Configure `peer.discovery` explicitly on each node:

```yaml
peer:
  catalog_grant_directory: /var/lib/catalog-proxy/catalog-grants
  discovery:
    enabled: true
    interface: eth0
    advertise_url: https://proxy-a.local:9293
```

`advertise_url` is that node's own HTTPS peer-listener origin; its port must match `peer.listen`, and
the URL host must match a DNS/IP subject alternative name on the peer certificate. It is announced
only on the selected interface. List up to 64 candidates with
`llama-catalog-proxy peer discover --config /config/config.yaml`; its JSON `truncated` field reports
when more results may be available. Discovery output is untrusted and does not enroll a member, create
credentials, configure a peer grant, or activate inference/path/settings routes. Pair using
`peer join --discover-node-id <node-id>` and a protected one-time invitation. The proxy starts its
advertisement only when the feature is enabled; if the selected interface cannot advertise, it logs a
warning and continues without discovery. Changes to the discovery settings require a proxy restart.
The separate `catalog_grant_directory` must be owner-only (mode `0700`); its grant file is mode `0600`.
To poll paired members
without static peer URLs or bearer credentials, each receiving node must also grant `catalog_read`
explicitly through the federation admin UI or the local CLI:

```sh
llama-catalog-proxy peer catalog-grants create --node-id node-b --acknowledge
```

Grant on both sides for bidirectional catalog exchange. These grants bind to the current paired
certificate fingerprint; certificate rotation requires a fresh grant. Inference, diagnostics,
settings, and path-service access are not implied. When a matching static outbound `PeerGrant` URL is
present it remains the polling source; remove that static URL to use the dynamically discovered mDNS
endpoint. Static token/scope grants remain available for other peer operations.

Dynamic inference requires two additional, independent approvals. On the caller, catalog read must
already be granted, then explicitly allow routing to that node:

```sh
llama-catalog-proxy peer inference-grants create --node-id node-b --route-outgoing --acknowledge
```

On the receiver, explicitly allow that caller to invoke local inference:

```sh
llama-catalog-proxy peer inference-grants create --node-id node-a --allow-incoming --acknowledge
```

The inbound and outbound inference flags are independent and bind to the current paired certificate.
Catalog read never grants inference; revoking catalog read also disables outbound dynamic inference
because the caller needs fresh model identities, but does not revoke an independent inbound inference
grant. A configured static outbound peer URL takes precedence for its node. Diagnostics, settings,
and path-service operations remain separately authorized.

mDNS is link-local. Verify multicast reachability from the proxy's own network namespace, not just
from the host. Separate Docker bridges can isolate mDNS traffic even when the hosts can discover one
another. If the proxy containers do not share a multicast-capable network, leave discovery disabled
and use static `PeerGrant` configuration.

### Optional operator-CA mutual TLS identity

For CA-verified peer identities, configure the same federation ID and operator CA bundle on every
member. Each node must generate and protect its own private key locally. Have the operator-managed CA
issue a certificate for that node with both `serverAuth` and `clientAuth` extended usages and exactly
one federation identity URI SAN, `spiffe://<federation-id>/node/<node-id>`. Never copy a node private
key to another host or put a CA private key in proxy configuration.

On the node, generate a key and CSR locally (replace the federation and node IDs with the configured
values). The CA must enforce the URI SAN and both TLS usages in its signing profile; requested CSR
extensions are not trusted as CA policy:

```sh
umask 077
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out node-a-key.pem
openssl req -new -key node-a-key.pem -subj "/CN=node-a" \
  -addext "subjectAltName=URI:spiffe://lab.example/node/node-a" \
  -out node-a.csr
```

After the external CA issues the certificate, install its leaf and any required intermediates in
`tls_cert_file`, keep the matching private key at `tls_key_file`, and restart to enable the mTLS
identity mode. The private key never leaves that node.

```yaml
peer:
  federation_id: lab.example
  client_ca_file: /config/federation-ca.pem
  client_crl_file: /config/federation.crl.pem
  crl_max_age: 24h
  membership_directory: /var/lib/llama-catalog-proxy/federation
  audit_directory: /var/lib/llama-catalog-proxy/audit
  catalog_grant_directory: /var/lib/llama-catalog-proxy/catalog-grants
  tls_cert_file: /config/node-a-cert.pem
  tls_key_file: /config/node-a-key.pem
```

`client_ca_file` and `client_crl_file` verify incoming client chains and revocation. For each outbound
peer, `ca_file` and `crl_file` verify that peer's server chain and revocation; the local
`tls_cert_file`/`tls_key_file` pair is also sent
as the client identity (include required intermediate certificates after the leaf in the PEM
certificate file). Both sides check the exact federation/node URI and the paired certificate
fingerprint. Outbound mTLS peer transports do not reuse connections, so a membership removal or CA
rotation is checked on the next request. Static `PeerGrant` requests still require their bearer token
and independently configured scope. Dynamic catalog polling accepts bearer-free `/peer/v1/report`
requests only when the mTLS identity is currently paired and an explicit `catalog_read` grant matches
that certificate fingerprint. Dynamic inference similarly requires separate caller `route_outgoing`
and receiver `allow_incoming` grants; neither scope is implied by the other or by pairing. Remove a
static outbound URL for a node when using its dynamically discovered endpoint. Existing peers must be
provisioned with certificates before enabling mTLS on either side.

Use short-lived certificates (maximum 30 days) and current CA-signed CRL bundles. Every issuing CA in
the chain must have a signed CRL in the configured bundle; missing, untrusted, revoked, future-dated,
or stale CRLs fail closed. Use full CRLs; delta/indirect CRLs and unsupported critical CRL extensions
are rejected. The default `crl_max_age` is 24 hours; configure between one minute and 30
days to match the CA's publication cadence. Global certificate revocation requires distributing the
new CRL to every node. A local membership revoke blocks that node immediately but is not a substitute
for CA revocation at other nodes.

Certificate issuance, trust-root distribution, CRL publication, and renewal remain operator-PKI
responsibilities; the proxy does not fetch CRLs or OCSP. CA, CRL, and node certificate files are loaded
at startup/config reload; replacing file contents alone does not reload them. Freshness is checked on
each mTLS request, so an in-memory CRL fails closed after its `nextUpdate` or configured max age.
Membership and permission grants remain separate: paired identity membership is stored in the protected
`membership_directory`, while operation scopes remain explicit peer grants. The directory must
already exist with owner-only permissions; updates are serialized across local CLI and proxy
processes, and the membership record file is written with mode `0600`. Pairing state permission/owner
checks are currently supported on Linux, macOS, FreeBSD, OpenBSD, and NetBSD; other operating systems
fail closed until an equivalent ACL verifier is available. Invitations are not scope grants.

### Local audit evidence

`audit_directory` is required when `peer.federation_id` is enabled. Its owner-only store keeps local
audit events for 30 days, up to 10,000 records, 16 MiB total, and 2 MiB per day. It records
action/outcome, relevant node/target/model IDs, and OIDC issuer/subject for
verified local browser actions. Local CLI events identify the service-account UID. Remote peer actions
record the verified requester node while the human user is explicitly `unknown`; no user assertion or
browser identity is forwarded between nodes. Bearer tokens, invitation codes, settings values, raw
YAML, and inference content are never stored in audit events.

The audit UI/API is restricted to `administer_federation`. Privileged actions fail before execution if
a start record cannot be durably stored; if completion cannot be recorded after an action, the event
remains `started/unknown` and the outcome must be inspected rather than retried automatically. The log
is protected local evidence, not a signed tamper-proof export; use a separate host audit/backup system
for independent retention. If its capacity is reached, new privileged actions fail closed.

### Federation backup and recovery

`membership_directory/pairing.json` contains paired node IDs, current certificate fingerprints,
revoked fingerprints, invitation hashes, and consumed-invitation replay evidence. It does not contain
private keys, raw invitation codes, peer bearer grants, or CA keys. Treat it as protected identity
state, and back it up separately from configuration, CA/CRL files, audit records, and operation stores.
The proxy cannot detect a restore of the entire host to an old snapshot; a stale but not-yet-expired
CA-signed CRL can permit revocation delay up to the configured `crl_max_age`.

After any restore where current identity/revocation state cannot be proven:

1. Keep peer communication disabled while checking the current CA CRL and the restored member list.
2. If state freshness is uncertain, do not restore the old `pairing.json` as active trust. Have the CA
   revoke prior certificates and issue new short-lived node certificates, then distribute the current
   CRL to every node.
3. Start with an empty protected membership store and re-pair using new one-time invitations.
4. Reapply peer operation scopes separately; pairing itself never restores scopes or bearer tokens.

If the current CA CRL is absent, invalid, or stale, mTLS verification fails closed. The local CLI can
revoke and re-pair identities when OIDC is unavailable, but it cannot replace the operator CA's global
revocation action.

During an IdP outage, the web panel denies login rather than falling back to anonymous access; the
local service-account CLI remains available for membership revoke/re-pair. During a CA or network
outage, existing peer traffic works only while its certificate and loaded CRLs remain valid; after
`nextUpdate`/`crl_max_age`, federation traffic fails closed and report receipts become stale. Local
catalog and non-peer operations remain independent of a central dashboard or CRL-distribution service.

### Certificate renewal

Renew before the current 30-day certificate expires. There is no implicit overlap: a local invitation
re-pair replaces the member fingerprint and records the old fingerprint as revoked. For a multi-node
federation, update each owner's member record with the new certificate and distribute/reload the CA CRL
on every node. Until the updated CRL is loaded, stale-policy acceptance is bounded by `crl_max_age`;
there is no automatic global propagation.

1. Generate a fresh key and CSR on the node, have the operator CA issue a certificate with the same
   federation/node URI, and prepare the updated CRL.
2. Create a new one-time invitation for that existing node ID on each peer that stores its identity.
3. Install the new cert/key on the renewing node, update its CRL files, and restart/reload it. Use the
   CLI `peer join` or the OIDC pairing panel to consume each invitation; peer grants/scopes remain
   unchanged.
4. Install and reload the current CRL and certificate bundle on every node. Verify the policy panel is
   fresh and the report receipt status recovers before removing old backup material.

### Pairing and grants

An authorized local `administer_federation` user can create an invitation and join another node from
the `/admin/` pairing panel. Before joining from the panel, list the issuing node's HTTPS origin in
the joining node's server configuration:

```yaml
peer:
  pairing_join_origins:
    - https://node-a.example
```

The panel accepts only those configured destinations (an optional trailing slash is ignored).
An omitted or empty list disables web joins, but not invitation creation. The CLI does not require
this allowlist and uses the same pairing store. Run it as the proxy service account, which must own
the protected membership directory:

```sh
llama-catalog-proxy peer invite create --config /config/config.yaml --node-id node-b
llama-catalog-proxy peer invite list --config /config/config.yaml
llama-catalog-proxy peer join --config /config/config.yaml --url https://node-a.example \
  --expected-node-id node-a \
  --invitation-file /run/private/node-a-invitation.json
llama-catalog-proxy peer members list --config /config/config.yaml
llama-catalog-proxy peer members revoke --config /config/config.yaml --node-id node-b
```

When mDNS discovery is enabled, `peer join` can select a candidate without manually supplying its
URL:

```sh
llama-catalog-proxy peer join --config /config/config.yaml --discover-node-id node-a \
  --invitation-file /run/private/node-a-invitation.json
```

The selected node ID is checked against the peer's TLS identity before the invitation is submitted.
Pairing still requires the protected one-time invitation; truncated candidate lists and ambiguous
multiple endpoints for one node ID are rejected. This avoids manually supplying the URL for pairing,
but it does not itself grant catalog access. With `catalog_grant_directory` configured, report clients
are created automatically for currently paired identities that have an active, separate catalog-read
grant; endpoints are resolved from mDNS during refresh. A static outbound `PeerGrant` takes precedence
for its node. Dynamic inference uses separate per-peer caller and receiver grants, as documented below;
catalog access never implies inference permission.

For dynamic inference, grant caller routing only after catalog read is approved on that caller:

```sh
llama-catalog-proxy peer catalog-grants create --node-id node-b --acknowledge
llama-catalog-proxy peer inference-grants create --node-id node-b --route-outgoing --acknowledge
```

On `node-b`, separately approve inbound inference from `node-a`:

```sh
llama-catalog-proxy peer inference-grants create --node-id node-a --allow-incoming --acknowledge
```

`route_outgoing` and `allow_incoming` are distinct permissions bound to the paired certificate
fingerprint. Both sides must grant their direction; catalog-read access is still separate. Revoking
catalog read also disables outbound dynamic inference because model discovery depends on its reports;
it does not revoke inbound inference. Diagnostics, settings, and path-service operations require their
own grants.

The `invite create` JSON output includes the one-time secret code. Transfer it out of band and keep
any temporary file owner-only (for example, create it under `umask 077`). `peer join` accepts either
that JSON output or the raw code from a protected regular file; it deliberately does not accept the
secret as a command-line argument. The web panel displays a new code only once, and its invitation
list never returns codes. Create and join actions use the same pairing store as the CLI, so concurrent
operations serialize safely across processes.

Both interfaces perform only identity pairing. They do not add catalog-read or other operation grants.
An administrator must explicitly grant catalog read through the admin panel or `peer catalog-grants`
CLI; static bearer-token and operation grants remain separately configured. Revoking a paired member
immediately blocks it locally and prevents re-pairing with that revoked certificate. Also revoke any
active catalog-read grant, remove or rotate configured static bearer grants, and follow the operator
PKI's revocation procedure for complete credential revocation.

### Onboarding readiness panel

When `management_ui` is configured, `administer_federation` users also see a read-only
onboarding-readiness panel in `/admin/`. It calls two BFF endpoints on the admin origin, both
GET-only and rejecting query parameters. Both endpoints record an audit event and fail closed with
HTTP 503 when the audit store is unavailable, so discovery and plan lookups do not proceed without
audit evidence:

- `GET /admin/api/v1/federation/onboarding/discovery` performs a bounded mDNS browse using the
  loaded `peer.discovery` settings; the request cannot choose an interface or timeout. It returns
  up to 64 candidates with an explicit `untrusted: true` marker and a `truncated` flag. It fails
  closed when discovery is disabled, unconfigured, busy, or errors.
- `GET /admin/api/v1/federation/onboarding/plan/{nodeID}` returns a secret-free handoff summary
  for one configured peer: coupling direction, scope names, and configured/not-configured flags
  for URL, tokens, CA trust, and CRL. Token values, endpoint URLs, and certificate paths are
  never returned. A node without a configured grant returns not found; nothing is inferred.

The panel never pairs, grants, enrolls, refreshes peers, or writes configuration. Selecting a
discovered candidate only fills the plan form with its node ID; pairing still requires the
protected one-time invitation flow above. Selecting a candidate is not authentication. Certificate
issuance, CA/CSR handling, private-key generation and protection, CRL publication, and remote
service restarts remain manual operator-PKI steps outside the panel and wizard.

### Peer routing and request limits

Readiness evidence is limited to the last completed local `/ready` health check for each explicitly
owned backend. Peer reports do not trigger probes. Before a check the status is `unknown`; canceled
checks do not replace the last completed observation. Results include their actual observation time
and source freshness, using `models_cache_ttl` as the freshness window. A ready health endpoint
does not prove a specific model is loaded or inference will succeed. Omitted readiness evidence
means it was not supplied, not that the backend is healthy.
The default `models_cache_ttl` is five minutes. For peer-published models, the owner applies this
TTL to the catalog observation and includes its absolute `expires_at` in each report. The owner
refreshes explicitly owned backend catalogs in the background before that TTL expires; this does
not depend on frontend `/v1/models` traffic. A receiver requires both a fresh peer report and
unexpired owner evidence. Report freshness is a separate 30-second connectivity check and does not
reset or extend the owner catalog's expiration. Failed owner catalog refreshes never extend it.

For outbound exchange, configure the peer's HTTPS origin and its separately issued token. The optional
`ca_file` replaces system trust with the specified PEM trust roots; without it, system roots are
used. Peers are polled at most every 15 seconds with bounded concurrency, a five-second timeout, no
redirects, and report validation against the configured node ID. Polling runs more frequently when
needed to refresh catalogs configured with a shorter `models_cache_ttl`. A failed refresh preserves
the last report as stale for at most 15 minutes. A successful receipt is considered fresh for
30 seconds; receipt freshness does not prove that the underlying source observations are fresh or
extend their owner-provided expiration. Peer outages do not change local readiness.

The public catalog includes peer models under `@peer/<node>/<backend>/<model>`, where backend and
local model ID are unpadded base64url encodings of their exact UTF-8 bytes. Identical names and
aliases on different owners/backends remain distinct. The `@peer/` namespace is reserved when the
peer listener is enabled at startup; conflicting local catalog IDs are omitted. Stale peer models
remain visible but cannot be routed. Routing also requires a fresh receipt, fresh source
observation, matching owner incarnation/configuration, and the explicit inference grants. A stale,
missing, malformed, or disabled peer never falls back to the default backend. Source clocks must be
sufficiently synchronized; future timestamps are treated as unknown for routing.

Peer inference supports JSON and multipart requests on the proxy's known inference POST paths,
without query parameters. Incoming client authorization and arbitrary headers are not sent to the
peer; the owner applies its own backend credentials. `X-Forwarded-For` and `X-Real-IP` are preserved
for llama-swap's activity `Source/Caller` and in-flight `Address` attribution. When neither address
header is provided, the requesting proxy supplies the connection address as `X-Forwarded-For`.
Forwarded addresses are informational and may be inaccurate; they do not identify or authorize a
caller. Multipart part headers other than
`Content-Disposition` and `Content-Type` are stripped for peer traffic. When peer routing is
enabled, multipart inference bodies are buffered for model inspection and limited by
`max_json_request_body_bytes`; local multipart requests within that limit remain unchanged.
Encoded or unsupported inference content types are rejected, and malformed JSON inference requests
return an error rather than falling back.

With `diagnostics_api_key` configured, `GET /diagnostics/v1/peers` lists peer receipt statuses;
`?node_id=node-b` includes that peer's bounded report and source evidence. These endpoints use the
existing diagnostics bearer token, not a peer token. Reloading configuration clears peer snapshots,
then starts new refreshes; removed peers disappear immediately.

### Remote settings delegation

Remote settings delegation requires an operator-owned target. An owner associates an explicitly
owned backend with a local management target using `peer.management_targets`, for example
`management_targets: {local: llama-swap}`. This binding is not evidence that the backend actually uses
that target. `manage_settings: true` is a coarse per-peer ceiling; mTLS peers additionally require an
owner grant bound to the paired requester, backend, target, and model scope, either with a finite
expiry or the explicit until-revoked opt-in below. Grants
never enable inference, path services, trust changes, or arbitrary commands. Legacy bearer-only peers
retain the existing static scope behavior during migration. The outgoing `route_management: true`
setting only allows the requester node to contact that configured peer; it does not grant owner-side
permission.

The owner grants targeted model settings through the local OIDC administrator panel/API or the local
service-account CLI. Browser initiation requires the `configure_models` role; a non-browser caller
continues to use `management.delegation_token`. Grant creation/revocation requires the local
`administer_federation` role or service-account access. The existing 023 proposal/review/apply flow
remains authoritative, and both the static `ManageSettings` ceiling and current durable target/model
grant are checked on each proposal, recovery, apply, and operation lookup. Revocation blocks the next
authorization check; it does not cancel a write already past its authorization boundary.

The CLI grant commands are `peer grants create`, `peer grants list`, and `peer grants revoke`. The
create command requires a requester node, locally owned backend, comma-separated model IDs, and a
bounded expiry — unless the explicit until-revoked opt-in below is chosen. A confirmation flag is
required because this changes owner authorization.

#### All-model and until-revoked grant opt-ins

Both scopes are explicit higher-risk opt-ins; the recommended default remains a finite expiry of
5 minutes to 90 days with an explicit model list.

- **All-model scope.** The reserved value `*` is valid only as the sole entry in `model_ids`
  (CLI: `--models *`; API: `model_ids:["*"]`). A mixed or duplicated wildcard list is rejected.
  An all-model grant is not authorization of every node: it remains bound to the same
  requester node, backend, target, and `manage_settings` ceiling tuple, and each additional paired
  node needs its own explicit grant. It also does not let the requester propose models absent from
  the owner's target configuration: it covers every model that exists on that configured target
  when requested, including models added later, and a proposal for a model not present in the
  target still fails the normal target/review checks. Wildcard grants audit with a blank model ID
  rather than a fake identity.
- **Until-revoked scope.** API creation sets `until_revoked:true` with an empty `expires_in`;
  the CLI passes `--until-revoked`, which cannot be combined with an explicit `--expires-in`.
  A zero/omitted `expires_at` means no expiry: the grant stays active until explicitly revoked
  through `peer grants revoke` or the owner grant panel's revoke control. The admin UI requires a
  separate acknowledgment checkbox in addition to the normal grant confirmation. Finite expiry
  remains the default; no-expiry never lapses on its own, so plan the manual revocation before
  granting it.
- **Compatibility.** These semantics require both nodes to run a compatible version. An older
  requester validates a received grant's expiry strictly and rejects a no-expiry record
  fail-closed, so an until-revoked grant stops working on a not-yet-upgraded requester. Upgrade
  both ends before creating or relying on until-revoked grants; the grant JSON schema is unchanged
  and no migration is required.

The grant JSON schema, store layout, and revocation path are unchanged; these opt-ins only widen
what an existing owner grant may cover.

When `management_ui` is configured, `administer_federation` users also get a read-only owner review
panel on the admin origin, distinct from the `configure_models`-gated delegation APIs:

- `GET /admin/api/v1/management/owner/proposals` lists expired orphaned delegated review
  candidates from this node's protected stores. It is a store query; cleanup is an explicit,
  separate `POST /admin/api/v1/management/owner/proposals/cleanup` action that removes only the
  explicitly named IDs, rechecking expiry and operation-ledger absence. Cleanup never retries or
  re-sends a mutation.
- `GET /admin/api/v1/management/owner/operations/{proposalID}/{operationID}` inspects one exact
  operation; a proposal/operation mismatch with this owner node returns not found.
- `POST /admin/api/v1/management/owner/operations/{proposalID}/{operationID}/review` records that
  an unknown outcome was reviewed. It requires both explicit acknowledgements and stores only the
  review record. The outcome remains unknown: review never resolves it and there is no retry
  route anywhere in the panel.

These BFF routes call the local delegated stores in-process; they do not forward to the
management listener and never surface the backup token. Role and CSRF denials are recorded as audit
events, and every route here fails closed with HTTP 503 when the audit store is unavailable rather
than proceeding without audit evidence. The machine-to-machine management-listener routes in
[management](management.md) keep their separate bearer credentials; browser review actions here
add no new credential exposure.

For owner-side delegated management, `management.delegated_store` uses separate protected directories:

```yaml
management:
  delegated_store:
    proposal_directory: /state/delegated-proposals
    operation_directory: /state/delegated-operations
    grant_directory: /state/delegated-grants
```

An existing `backup_store` is required. The proposal, operation, grant, and backup directories must
already exist, be owned by the proxy user with no group/world permissions, and be separate from each
other, targets, ingestion data, and benchmark reports. In mTLS mode, `grant_directory` is required
when any peer has `manage_settings: true`. Preserve each store and the operation-store clock marker
across restarts. Stale backup restoration is not auto-detected; follow the credential-recovery
procedure above and re-issue identities if current state is uncertain. The protected owner-grant and
model-target store operations are currently supported on Linux; other platforms fail closed.

Adding the listener, changing its address or node ID requires a restart. Scope ceilings, target
bindings, CRL max age, and TLS/CRL paths reload with the configuration; removing `peer` disables peer
access. Certificate/CRL contents are reloaded when the configuration file changes. Invalid reloads
retain the previous configuration. The client listener reserves `/peer` while the peer listener is
configured at startup, preventing peer credentials sent to that path from reaching a backend.
