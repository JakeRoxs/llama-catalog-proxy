# Operator guide

For installation and basic routing, start with the [README](README.md#getting-started). You don't need to enable any optional features to run the proxy.

## Check a running proxy

These examples use the default host port from the Compose setup:

```sh
curl -fsS http://127.0.0.1:9292/health
curl -sS -i http://127.0.0.1:9292/ready
curl -fsS http://127.0.0.1:9292/v1/models
```

- **Is the proxy up?** `/health` checks the proxy without contacting backends.
- **Can it reach the backends?** `/ready` returns `503` if the default backend fails its probe. Optional backend failures appear in the response without failing readiness. Readiness doesn't mean a model is loaded.
- **Which model ID should I send?** Copy the public ID from `/v1/models`, including any backend prefix. If a request fails, use its proxy-generated request ID to find the matching [request log](operator-guide/diagnostics.md#request-logs).

<a name="contents"></a>

## Find the procedure you need

| I want to… | Go to |
| --- | --- |
| <a name="configuration"></a><a name="configuration-reference"></a><a name="configuration-hot-reload"></a>Change routes, backend URLs, or timeouts | [Configuration example and environment overrides](operator-guide/configuration.md) · [Hot reload and restart rules](operator-guide/configuration.md#configuration-hot-reload) |
| <a name="diagnostics-and-observability"></a><a name="protected-diagnostics-query-api"></a><a name="on-demand-diagnostics"></a><a name="agent-facing-mcp-diagnostics"></a><a name="request-logs"></a>Investigate failures or latency | [Request logs](operator-guide/diagnostics.md#request-logs) · [Timing and history](operator-guide/diagnostics.md#diagnostics-and-observability) · [Protected API](operator-guide/diagnostics.md#protected-diagnostics-query-api) · [One-shot report](operator-guide/diagnostics.md#on-demand-diagnostics) · [MCP adapter](operator-guide/diagnostics.md#agent-facing-mcp-diagnostics) |
| <a name="experimental-local-configuration-read-and-preview"></a><a name="experimental-durable-proposals"></a><a name="experimental-new-entry-review"></a><a name="experimental-backup-recovery"></a><a name="experimental-reviewed-apply-and-rollback"></a><a name="experimental-administrator-web-ui"></a>Review, apply, or undo a model setting | [Preview and proposals](operator-guide/management.md) · [Apply and rollback](operator-guide/management.md#experimental-reviewed-apply-and-rollback) · [Administrator UI](operator-guide/management.md#experimental-administrator-web-ui) |
| <a name="experimental-local-gguf-downloads"></a><a name="administrator-panel-ingestion-and-registration"></a>Download, adopt, or register a GGUF | [Ingestion](operator-guide/gguf-ingestion.md) · [Interrupted-job recovery](operator-guide/gguf-ingestion.md#check-job-results-and-recover) · [Administrator panel](operator-guide/gguf-ingestion.md#administrator-panel-ingestion-and-registration) |
| <a name="controlled-synthetic-benchmark-runs"></a><a name="experimental-benchmark-web-ui"></a><a name="experimental-ab-variant-workflows"></a>Compare synthetic runs or review an A/B variant | [Benchmark CLI and web UI](operator-guide/benchmarks.md) · [A/B variant workflow](operator-guide/benchmarks.md#experimental-ab-variant-workflows) |
| <a name="experimental-peer-federation"></a><a name="optional-operator-ca-mutual-tls-identity"></a><a name="local-audit-evidence"></a><a name="federation-backup-and-recovery"></a><a name="certificate-renewal"></a>Connect peers, grant access, or renew certificates | [Peer federation](operator-guide/federation.md) · [Backup and recovery](operator-guide/federation.md#federation-backup-and-recovery) · [Certificate renewal](operator-guide/federation.md#certificate-renewal) |
| <a name="ollama"></a><a name="ollama-catalog-enrichment"></a>Connect Ollama or enrich its catalog | [Ollama setup](operator-guide/ollama.md) |
| <a name="comfyui-integration"></a>Route ComfyUI or coordinate shared GPU use | [ComfyUI routing and GPU admission](operator-guide/comfyui.md) |
| <a name="container-image-publishing"></a>Publish a container image | [Container image publishing](README.md#container-image-publishing) |

## Before making changes

- Keep the client listener on loopback or a trusted network. Use [HTTPS and access controls](README.md#configuration) before exposing it to untrusted clients, and keep each feature's credentials separate.
- Use a [preview and reviewed proposal](operator-guide/management.md) before changing a model's configuration. A file write does not prove the backend applied the setting.
- Benchmark runs send real inference and can interfere with other users. After an uncertain write or interrupted job, inspect the relevant status and recovery procedure before retrying.
